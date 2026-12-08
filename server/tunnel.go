package server

import (
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-idp/agent/entities"
	"github.com/go-zoox/logger"
	"github.com/go-zoox/websocket"
)

const (
	// tunnelSessionKey 隧道会话存在连接上的 key
	tunnelSessionKey = "agent.tunnel.session"
	// tunnelReadLimit 单条 binary 帧上限（8MB，防止恶意客户端打爆内存）
	tunnelReadLimit = 8 << 20
	// tunnelChunkSize 双端每次读写的分片大小
	tunnelChunkSize = 32 << 10
	// tunnelQueueSize 单条隧道待写队列长度（队列满说明对端读不动，直接断开做背压）
	tunnelQueueSize = 128
)

// tunnelService 是「TCP over WebSocket」的服务端实现。
//
// 协议（V1）：
//  1. 客户端连 /tunnel（Basic 认证在 HTTP 层完成），header 带 X-Agent-Tunnel-Target: host:port；
//  2. 服务端校验端口/地址白名单 → net.DialTimeout 连目标 → 回 text {"type":"ready"}；
//  3. 之后双向 binary 帧透传原始字节；text {"type":"fin"} 表示半关闭，{"type":"close"} 表示关闭；
//  4. 任一端断开/目标 EOF 时清理会话；服务端每秒只做计数，不做调度。
type tunnelService struct {
	cfg          *Config
	allowedCIDRs []netip.Prefix

	mu       sync.Mutex
	sessions map[string]*tunnelSession
}

// tunnelSession 一条 TCP ↔ WebSocket 的会话
type tunnelSession struct {
	svc    *tunnelService
	id     string
	target string
	remote net.Conn

	msgCh   chan []byte
	closeCh chan struct{}

	closeOnce sync.Once

	bytesIn  int64 // websocket -> target
	bytesOut int64 // target -> websocket
}

// createTunnelService 注册隧道 WebSocket 服务的回调。
func createTunnelService(cfg *Config) func(server websocket.Server) {
	svc := &tunnelService{
		cfg:      cfg,
		sessions: map[string]*tunnelSession{},
	}

	for _, cidr := range cfg.TunnelAllowedCIDRs {
		prefix, err := netip.ParsePrefix(strings.TrimSpace(cidr))
		if err != nil {
			logger.Warnf("[tunnel] ignore invalid tunnel_allowed_cidrs entry %q: %s", cidr, err)
			continue
		}
		svc.allowedCIDRs = append(svc.allowedCIDRs, prefix)
	}

	return func(server websocket.Server) {
		server.OnConnect(svc.handleConnect)
		server.OnTextMessage(svc.handleTextMessage)
		server.OnBinaryMessage(svc.handleBinaryMessage)
		server.OnClose(svc.handleClose)
		server.OnError(func(conn websocket.Conn, err error) error {
			if conn != nil {
				logger.Debugf("[tunnel][id: %s] error: %s", conn.ID(), err)
			}
			return nil
		})
	}
}

func (s *tunnelService) handleConnect(conn websocket.Conn) error {
	conn.Raw().SetReadLimit(tunnelReadLimit)

	if s.cfg.IsTunnelDisabled {
		s.reject(conn, entities.TunnelErrorNotEnabled, "TCP forwarding is disabled on this agent")
		return nil
	}

	target := strings.TrimSpace(conn.Request().Header.Get(entities.TunnelTargetHeader))
	if target == "" {
		s.reject(conn, entities.TunnelErrorTargetNotAllowed,
			fmt.Sprintf("missing %s header (expected host:port)", entities.TunnelTargetHeader))
		return nil
	}

	if err := s.validateTarget(target); err != nil {
		s.reject(conn, entities.TunnelErrorTargetNotAllowed, err.Error())
		return nil
	}

	if s.active() >= s.cfg.TunnelMaxConnectionsOrDefault() {
		s.reject(conn, entities.TunnelErrorTooManyConnections,
			fmt.Sprintf("too many tunnel connections (max: %d)", s.cfg.TunnelMaxConnectionsOrDefault()))
		return nil
	}

	startedAt := time.Now()
	remote, err := net.DialTimeout("tcp", target, s.cfg.TunnelDialTimeoutDuration())
	if err != nil {
		s.reject(conn, entities.TunnelErrorTargetUnreachable,
			fmt.Sprintf("failed to connect target %s: %s", target, err))
		return nil
	}

	if err := s.validateRemoteAddress(remote); err != nil {
		_ = remote.Close()
		s.reject(conn, entities.TunnelErrorTargetNotAllowed, err.Error())
		return nil
	}

	session := &tunnelSession{
		svc:     s,
		id:      conn.ID(),
		target:  target,
		remote:  remote,
		msgCh:   make(chan []byte, tunnelQueueSize),
		closeCh: make(chan struct{}),
	}

	if err := s.add(conn.ID(), session); err != nil {
		_ = remote.Close()
		s.reject(conn, entities.TunnelErrorTooManyConnections, err.Error())
		return nil
	}

	if err := conn.Set(tunnelSessionKey, session); err != nil {
		session.close()
		s.reject(conn, entities.TunnelErrorInternal, err.Error())
		return nil
	}

	// 先回 ready，再开始双向透传，避免目标数据抢在 ready 前面。
	if err := writeTunnelMessage(conn, entities.TunnelMessage{Type: entities.TunnelMessageReady}); err != nil {
		logger.Warnf("[tunnel][id: %s] failed to send ready: %s", session.id, err)
		session.close()
		return nil
	}

	state.Tunnel.Total.Inc(1)
	state.Tunnel.Active.Inc(1)

	logger.Infof("[tunnel][id: %s] opened target=%s from=%s", session.id, target, conn.Request().RemoteAddr)

	go session.writeToTarget(conn)
	go session.readFromTarget(conn, startedAt)

	return nil
}

func (s *tunnelService) handleTextMessage(conn websocket.Conn, message []byte) error {
	session := s.session(conn)
	if session == nil {
		return nil
	}

	var msg entities.TunnelMessage
	if err := json.Unmarshal(message, &msg); err != nil {
		logger.Debugf("[tunnel][id: %s] ignore invalid text message: %s", session.id, err)
		return nil
	}

	switch msg.Type {
	case entities.TunnelMessageFin:
		if tcpConn, ok := session.remote.(*net.TCPConn); ok {
			_ = tcpConn.CloseWrite()
		}
	case entities.TunnelMessageClose:
		session.close()
	default:
		logger.Debugf("[tunnel][id: %s] ignore text message type=%s", session.id, msg.Type)
	}

	return nil
}

func (s *tunnelService) handleBinaryMessage(conn websocket.Conn, message []byte) error {
	session := s.session(conn)
	if session == nil {
		return nil
	}

	data := make([]byte, len(message))
	copy(data, message)

	select {
	case session.msgCh <- data:
	default:
		// 队列满 = 目标端读不动，主动断开，让上层重连（避免无限堆积）
		logger.Warnf("[tunnel][id: %s] write queue is full, closing tunnel", session.id)
		session.close()
	}

	return nil
}

func (s *tunnelService) handleClose(conn websocket.Conn, code int, message string) error {
	session := s.session(conn)
	if session == nil {
		return nil
	}

	logger.Infof("[tunnel][id: %s] closed target=%s code=%d message=%s", session.id, session.target, code, message)
	session.close()

	return nil
}

func (s *tunnelService) active() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()

	return int64(len(s.sessions))
}

func (s *tunnelService) session(conn websocket.Conn) *tunnelSession {
	value := conn.Get(tunnelSessionKey)
	if value == nil {
		return nil
	}

	session, _ := value.(*tunnelSession)
	return session
}

func (s *tunnelService) add(id string, session *tunnelSession) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if int64(len(s.sessions)) >= s.cfg.TunnelMaxConnectionsOrDefault() {
		return fmt.Errorf("too many tunnel connections (max: %d)", s.cfg.TunnelMaxConnectionsOrDefault())
	}

	s.sessions[id] = session
	return nil
}

func (s *tunnelService) remove(id string) {
	s.mu.Lock()
	_, ok := s.sessions[id]
	delete(s.sessions, id)
	s.mu.Unlock()

	if ok {
		state.Tunnel.Active.Dec(1)
	}
}

// close 幂等关闭会话：关通道 + 关目标连接 + 从会话表移除。
func (s *tunnelSession) close() {
	s.closeOnce.Do(func() {
		close(s.closeCh)
		_ = s.remote.Close()

		if s.svc != nil {
			s.svc.remove(s.id)
		}
	})
}

func (s *tunnelSession) writeToTarget(conn websocket.Conn) {
	for {
		select {
		case data := <-s.msgCh:
			if _, err := s.remote.Write(data); err != nil {
				logger.Debugf("[tunnel][id: %s] failed to write target: %s", s.id, err)
				s.close()
				return
			}

			atomic.AddInt64(&s.bytesIn, int64(len(data)))
			state.Tunnel.BytesIn.Inc(int64(len(data)))
		case <-s.closeCh:
			return
		}
	}
}

func (s *tunnelSession) readFromTarget(conn websocket.Conn, startedAt time.Time) {
	defer func() {
		// 目标已结束：通知对端 fin，稍等让帧发出后关闭 WebSocket。
		_ = writeTunnelMessage(conn, entities.TunnelMessage{Type: entities.TunnelMessageFin})
		time.Sleep(20 * time.Millisecond)
		_ = conn.Close()
		s.close()

		logger.Infof("[tunnel][id: %s] finished target=%s duration=%s bytes_in=%d bytes_out=%d",
			s.id, s.target, time.Since(startedAt).Round(time.Millisecond),
			atomic.LoadInt64(&s.bytesIn), atomic.LoadInt64(&s.bytesOut))
	}()

	buf := make([]byte, tunnelChunkSize)
	for {
		n, err := s.remote.Read(buf)
		if n > 0 {
			if writeErr := conn.WriteBinaryMessage(buf[:n]); writeErr != nil {
				return
			}

			atomic.AddInt64(&s.bytesOut, int64(n))
			state.Tunnel.BytesOut.Inc(int64(n))
		}

		if err != nil {
			return
		}
	}
}

// reject 在握手阶段拒绝连接：回 error 控制帧后关闭（fail closed）
func (s *tunnelService) reject(conn websocket.Conn, kind, message string) {
	state.Tunnel.Rejected.Inc(1)
	logger.Warnf("[tunnel][id: %s] rejected kind=%s: %s", conn.ID(), kind, message)

	_ = writeTunnelMessage(conn, entities.TunnelMessage{
		Type:    entities.TunnelMessageError,
		Kind:    kind,
		Message: message,
	})
	_ = conn.Close()
}

func writeTunnelMessage(conn websocket.Conn, message entities.TunnelMessage) error {
	body, err := json.Marshal(message)
	if err != nil {
		return err
	}

	return conn.WriteTextMessage(body)
}

// validateTarget 校验目标地址：host:port 形态、端口白名单、字面量 IP 的保留地址检查。
func (s *tunnelService) validateTarget(target string) error {
	host, portText, err := net.SplitHostPort(target)
	if err != nil {
		return fmt.Errorf("invalid target %q (expected host:port): %s", target, err)
	}

	port, err := strconv.Atoi(portText)
	if err != nil || port <= 0 || port > 65535 {
		return fmt.Errorf("invalid target port %q", portText)
	}

	if !s.cfg.IsTunnelPortAllowed(port) {
		return fmt.Errorf("target port %d is not allowed", port)
	}

	// 字面量 IP：先做保留地址检查；主机名在 dial 之后用实际远端 IP 再检查一次。
	if ip, parseErr := netip.ParseAddr(host); parseErr == nil {
		if err := s.validateIP(ip); err != nil {
			return err
		}
	}

	return nil
}

// validateRemoteAddress 用实际拨通的对端 IP 做白名单校验（防止 DNS 解析绕过字面量检查）。
func (s *tunnelService) validateRemoteAddress(conn net.Conn) error {
	tcpAddr, ok := conn.RemoteAddr().(*net.TCPAddr)
	if !ok {
		return fmt.Errorf("unexpected target address type: %T", conn.RemoteAddr())
	}

	ip, ok := netip.AddrFromSlice(tcpAddr.IP)
	if !ok {
		return fmt.Errorf("invalid target address: %s", tcpAddr.IP)
	}

	if err := s.validateIP(ip); err != nil {
		return err
	}

	return nil
}

func (s *tunnelService) validateIP(ip netip.Addr) error {
	ip = ip.Unmap()

	if !ip.IsValid() || ip.IsUnspecified() || ip.IsMulticast() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return fmt.Errorf("target address %s is not allowed", ip)
	}

	// 云厂商元数据地址始终拒绝（即便被配置进 allowed cidrs）
	if ip == netip.MustParseAddr("169.254.169.254") {
		return fmt.Errorf("target address %s is not allowed", ip)
	}

	if len(s.allowedCIDRs) > 0 {
		for _, prefix := range s.allowedCIDRs {
			if prefix.Contains(ip) {
				return nil
			}
		}

		return fmt.Errorf("target address %s is not in allowed cidrs", ip)
	}

	return nil
}
