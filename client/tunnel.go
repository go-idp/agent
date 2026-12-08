package client

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-idp/agent/entities"
	"github.com/go-zoox/websocket"
)

const (
	// DefaultTunnelPath 隧道 WebSocket 默认路径
	DefaultTunnelPath = "/tunnel"
	// tunnelHandshakeTimeout WebSocket 握手超时
	tunnelHandshakeTimeout = 10 * time.Second
	// tunnelReadyTimeout 等待服务端 ready 的超时
	tunnelReadyTimeout = 15 * time.Second
	// tunnelReadQueueSize 单条隧道待读队列长度
	tunnelReadQueueSize = 128
	// tunnelWriteChunkSize 单次 binary 帧最大字节数
	tunnelWriteChunkSize = 32 * 1024
	// tunnelReadLimit 单条 binary 帧上限（防止异常对端打爆内存）
	tunnelReadLimit = 8 << 20
)

// TunnelError 是隧道建立/使用过程中的可分类错误，platform 侧据此映射 EgressError。
type TunnelError struct {
	Kind    string
	Message string
}

func (e *TunnelError) Error() string {
	return fmt.Sprintf("agent tunnel error (kind: %s): %s", e.Kind, e.Message)
}

// DialTunnel 通过 Agent 的 /tunnel 端点打开一条到 target(host:port) 的 TCP 隧道，
// 返回的 net.Conn 可直接给上层协议使用（平台侧用它 + 本地监听实现数据库隧道）。
func DialTunnel(ctx context.Context, cfg *Config, target string) (net.Conn, error) {
	if cfg == nil {
		return nil, fmt.Errorf("client config is required")
	}

	if ctx == nil {
		ctx = context.Background()
	}

	u, err := url.Parse(cfg.Server)
	if err != nil {
		return nil, fmt.Errorf("invalid caas server address: %s", err)
	}

	u.Path = joinURLPath(u.Path, tunnelPathOrDefault(cfg))

	tunnelConn := &TunnelConn{
		readCh:  make(chan []byte, tunnelReadQueueSize),
		readyCh: make(chan struct{}),
		finCh:   make(chan struct{}),
		closed:  make(chan struct{}),
	}

	headers := http.Header{}
	if cfg.ClientID != "" || cfg.ClientSecret != "" {
		headers.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(cfg.ClientID+":"+cfg.ClientSecret)))
	}
	headers.Set(entities.TunnelTargetHeader, target)
	headers.Set("Sec-WebSocket-Protocol", entities.TunnelProtocol)

	wc, err := websocket.NewClient(func(opt *websocket.ClientOption) {
		opt.Context = ctx
		opt.Addr = u.String()
		opt.Headers = headers
		opt.ConnectTimeout = tunnelHandshakeTimeout
	})
	if err != nil {
		return nil, err
	}

	wc.OnConnect(func(conn websocket.Conn) error {
		conn.Raw().SetReadLimit(tunnelReadLimit)
		tunnelConn.setConn(conn)
		return nil
	})

	wc.OnTextMessage(func(conn websocket.Conn, message []byte) error {
		var msg entities.TunnelMessage
		if err := json.Unmarshal(message, &msg); err != nil {
			return nil
		}

		switch msg.Type {
		case entities.TunnelMessageReady:
			tunnelConn.markReady(nil)
		case entities.TunnelMessageError:
			tunnelConn.markReady(&TunnelError{Kind: msg.Kind, Message: msg.Message})
		case entities.TunnelMessageFin:
			tunnelConn.markReadEOF()
		case entities.TunnelMessageClose:
			tunnelConn.fail(fmt.Errorf("agent tunnel closed by server: %s", msg.Reason))
		}

		return nil
	})

	wc.OnBinaryMessage(func(conn websocket.Conn, message []byte) error {
		data := make([]byte, len(message))
		copy(data, message)

		select {
		case tunnelConn.readCh <- data:
		default:
			tunnelConn.fail(fmt.Errorf("agent tunnel read queue is full"))
		}

		return nil
	})

	wc.OnClose(func(conn websocket.Conn, code int, message string) error {
		closeErr := fmt.Errorf("agent tunnel connection closed (code: %d, message: %s)", code, message)

		// 服务端拒绝时「error 控制帧」与「关闭」可能乱序到达（事件分发是异步的），
		// 这里给控制帧一点送达时间，避免把可分类错误降级成 internal。
		if !tunnelConn.isReady() {
			go func() {
				select {
				case <-tunnelConn.readyCh:
				case <-time.After(2 * time.Second):
					tunnelConn.markReady(&TunnelError{Kind: entities.TunnelErrorInternal, Message: closeErr.Error()})
				}
			}()
		}

		tunnelConn.fail(closeErr)
		return nil
	})

	wc.OnError(func(conn websocket.Conn, err error) error {
		tunnelConn.fail(err)
		return nil
	})

	if err := wc.Connect(); err != nil {
		return nil, classifyTunnelError(err)
	}

	tunnelConn.setClient(wc)

	select {
	case <-tunnelConn.readyCh:
		if err := tunnelConn.readyError(); err != nil {
			_ = wc.Close()
			return nil, err
		}

		return tunnelConn, nil
	case <-time.After(tunnelReadyTimeout):
		_ = wc.Close()
		return nil, &TunnelError{
			Kind:    entities.TunnelErrorTargetUnreachable,
			Message: fmt.Sprintf("timeout waiting for tunnel ready (target: %s)", target),
		}
	case <-ctx.Done():
		_ = wc.Close()
		return nil, fmt.Errorf("canceled while waiting for tunnel ready: %s", ctx.Err())
	}
}

func tunnelPathOrDefault(cfg *Config) string {
	if strings.TrimSpace(cfg.TunnelPath) != "" {
		return strings.TrimSpace(cfg.TunnelPath)
	}

	return DefaultTunnelPath
}

func joinURLPath(base, addition string) string {
	base = strings.TrimSuffix(base, "/")
	if base == "" {
		return addition
	}

	return base + addition
}

// classifyTunnelError 把握手阶段的 HTTP/websocket 错误映射成可分类的 TunnelError
func classifyTunnelError(err error) error {
	text := err.Error()

	switch {
	case strings.Contains(text, "status: 401"), strings.Contains(text, "status: 403"):
		return &TunnelError{Kind: entities.TunnelErrorUnauthorized, Message: text}
	case strings.Contains(text, "status: 404"):
		return &TunnelError{Kind: entities.TunnelErrorNotEnabled, Message: text}
	default:
		return &TunnelError{Kind: entities.TunnelErrorInternal, Message: text}
	}
}

// TunnelConn 把一条 WebSocket 隧道适配成 net.Conn。
//
// 读：binary 帧 → Read；text fin → 读到 EOF；
// 写：Write → 分片 binary 帧；CloseWrite → text fin；
// 关闭：Close → text close + 关闭 WebSocket。
type TunnelConn struct {
	ws   websocket.Client
	conn websocket.Conn

	readCh  chan []byte
	readMu  sync.Mutex
	readBuf []byte

	readyCh   chan struct{}
	readyOnce sync.Once
	readyErr  error

	finCh   chan struct{}
	finOnce sync.Once

	closed    chan struct{}
	closeOnce sync.Once
	readErr   error
	readErrMu sync.Mutex

	writeMu sync.Mutex

	writeFinOnce sync.Once

	deadlineMu    sync.Mutex
	readDeadline  time.Time
	writeDeadline time.Time

	isReadyFlag int32
}

func (c *TunnelConn) setClient(ws websocket.Client) {
	c.writeMu.Lock()
	c.ws = ws
	c.writeMu.Unlock()
}

func (c *TunnelConn) setConn(conn websocket.Conn) {
	c.writeMu.Lock()
	c.conn = conn
	c.writeMu.Unlock()
}

func (c *TunnelConn) markReady(err error) {
	c.readyOnce.Do(func() {
		c.readyErr = err

		if err == nil {
			atomic.StoreInt32(&c.isReadyFlag, 1)
		}

		close(c.readyCh)
	})
}

func (c *TunnelConn) isReady() bool {
	return atomic.LoadInt32(&c.isReadyFlag) == 1
}

func (c *TunnelConn) readyError() error {
	if c.readyErr != nil {
		if tunnelErr, ok := c.readyErr.(*TunnelError); ok {
			return tunnelErr
		}

		return c.readyErr
	}

	return nil
}

func (c *TunnelConn) fail(err error) {
	c.closeOnce.Do(func() {
		c.readErrMu.Lock()
		c.readErr = err
		c.readErrMu.Unlock()
		close(c.closed)
	})
}

func (c *TunnelConn) markReadEOF() {
	c.finOnce.Do(func() {
		close(c.finCh)
	})
}

func (c *TunnelConn) Read(p []byte) (n int, err error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()

	if len(c.readBuf) > 0 {
		n = copy(p, c.readBuf)
		c.readBuf = c.readBuf[n:]
		return n, nil
	}

	// 优先取已到达的数据，其次 EOF/关闭（保证 fin 之前的数据不被丢弃）
	select {
	case data := <-c.readCh:
		n = copy(p, data)
		if n < len(data) {
			c.readBuf = data[n:]
		}

		return n, nil
	default:
	}

	deadline := c.getReadDeadline()
	if !deadline.IsZero() {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return 0, os.ErrDeadlineExceeded
		}

		timer := time.NewTimer(remaining)
		defer timer.Stop()

		select {
		case data := <-c.readCh:
			n = copy(p, data)
			if n < len(data) {
				c.readBuf = data[n:]
			}

			return n, nil
		case <-c.finCh:
			return 0, io.EOF
		case <-c.closed:
			return 0, c.getReadError()
		case <-timer.C:
			return 0, os.ErrDeadlineExceeded
		}
	}

	select {
	case data := <-c.readCh:
		n = copy(p, data)
		if n < len(data) {
			c.readBuf = data[n:]
		}

		return n, nil
	case <-c.finCh:
		return 0, io.EOF
	case <-c.closed:
		return 0, c.getReadError()
	}
}

func (c *TunnelConn) getReadError() error {
	c.readErrMu.Lock()
	defer c.readErrMu.Unlock()

	if c.readErr != nil {
		return c.readErr
	}

	return io.ErrClosedPipe
}

func (c *TunnelConn) Write(p []byte) (n int, err error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	if c.isClosed() {
		return 0, io.ErrClosedPipe
	}

	if c.isWriteDeadlineExceeded() {
		return 0, os.ErrDeadlineExceeded
	}

	if c.conn == nil {
		return 0, io.ErrClosedPipe
	}

	for offset := 0; offset < len(p); offset += tunnelWriteChunkSize {
		end := offset + tunnelWriteChunkSize
		if end > len(p) {
			end = len(p)
		}

		if err := c.conn.WriteBinaryMessage(p[offset:end]); err != nil {
			return n, err
		}

		n += end - offset
	}

	return n, nil
}

// CloseWrite 半关闭写方向：发送 text fin，读方向继续可用。
func (c *TunnelConn) CloseWrite() error {
	c.writeFinOnce.Do(func() {
		c.writeMu.Lock()
		defer c.writeMu.Unlock()

		if c.conn == nil || c.isClosed() {
			return
		}

		body, err := json.Marshal(entities.TunnelMessage{Type: entities.TunnelMessageFin})
		if err != nil {
			return
		}

		_ = c.conn.WriteTextMessage(body)
	})

	return nil
}

func (c *TunnelConn) Close() error {
	c.closeOnce.Do(func() {
		c.readErrMu.Lock()
		c.readErr = io.ErrClosedPipe
		c.readErrMu.Unlock()

		body, _ := json.Marshal(entities.TunnelMessage{Type: entities.TunnelMessageClose, Reason: "client closed"})

		c.writeMu.Lock()
		if c.conn != nil {
			_ = c.conn.WriteTextMessage(body)
		}
		c.writeMu.Unlock()

		if c.ws != nil {
			_ = c.ws.Close()
		}

		close(c.closed)
	})

	return nil
}

func (c *TunnelConn) isClosed() bool {
	select {
	case <-c.closed:
		return true
	default:
		return false
	}
}

// LocalAddr 返回隧道客户端的逻辑地址（无真实 socket）。
func (c *TunnelConn) LocalAddr() net.Addr {
	return tunnelAddr("agent-tunnel-client")
}

// RemoteAddr 返回隧道的逻辑地址。
func (c *TunnelConn) RemoteAddr() net.Addr {
	return tunnelAddr("agent-tunnel-server")
}

func (c *TunnelConn) SetDeadline(t time.Time) error {
	if err := c.SetReadDeadline(t); err != nil {
		return err
	}

	return c.SetWriteDeadline(t)
}

func (c *TunnelConn) SetReadDeadline(t time.Time) error {
	c.deadlineMu.Lock()
	c.readDeadline = t
	c.deadlineMu.Unlock()

	return nil
}

func (c *TunnelConn) SetWriteDeadline(t time.Time) error {
	c.deadlineMu.Lock()
	c.writeDeadline = t
	c.deadlineMu.Unlock()

	return nil
}

func (c *TunnelConn) getReadDeadline() time.Time {
	c.deadlineMu.Lock()
	defer c.deadlineMu.Unlock()

	return c.readDeadline
}

func (c *TunnelConn) isWriteDeadlineExceeded() bool {
	c.deadlineMu.Lock()
	defer c.deadlineMu.Unlock()

	if c.writeDeadline.IsZero() {
		return false
	}

	return time.Now().After(c.writeDeadline)
}

type tunnelAddr string

func (a tunnelAddr) Network() string { return "agent-tunnel" }
func (a tunnelAddr) String() string  { return string(a) }

var _ net.Conn = (*TunnelConn)(nil)
