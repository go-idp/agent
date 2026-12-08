package server

import (
	"context"
	"io"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-idp/agent/client"
	"github.com/go-idp/agent/entities"
	"github.com/go-zoox/websocket"
)

func newTunnelTestServer(t *testing.T, cfg *Config) *httptest.Server {
	t.Helper()

	wsServer, err := websocket.NewServer()
	if err != nil {
		t.Fatalf("failed to create websocket server: %s", err)
	}

	createTunnelService(cfg)(wsServer)

	ts := httptest.NewServer(wsServer)
	t.Cleanup(ts.Close)

	return ts
}

func wsURL(ts *httptest.Server) string {
	return "ws" + strings.TrimPrefix(ts.URL, "http")
}

// startEchoServer 起一个本地 TCP echo 服务，模拟目标数据库端口
func startEchoServer(t *testing.T) (addr string, port int, stop func()) {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %s", err)
	}

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}

			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(conn)
		}
	}()

	return listener.Addr().String(), listener.Addr().(*net.TCPAddr).Port, func() {
		listener.Close()
	}
}

func TestTunnelEcho(t *testing.T) {
	target, port, stopEcho := startEchoServer(t)
	defer stopEcho()

	cfg := &Config{
		ClientID:           "client-id",
		ClientSecret:       "client-secret",
		TunnelAllowedPorts: []int{port},
		TunnelDialTimeout:  2,
	}

	ts := newTunnelTestServer(t, cfg)

	conn, err := client.DialTunnel(context.Background(), &client.Config{
		Server:       wsURL(ts),
		ClientID:     "client-id",
		ClientSecret: "client-secret",
	}, target)
	if err != nil {
		t.Fatalf("failed to dial tunnel: %s", err)
	}
	defer conn.Close()

	payload := []byte("hello agent tunnel")
	if _, err := conn.Write(payload); err != nil {
		t.Fatalf("failed to write tunnel: %s", err)
	}

	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatalf("failed to read tunnel echo: %s", err)
	}

	if string(buf) != string(payload) {
		t.Fatalf("unexpected echo: %q", buf)
	}
}

func TestTunnelRejectsDisallowedPort(t *testing.T) {
	target, port, stopEcho := startEchoServer(t)
	defer stopEcho()

	cfg := &Config{
		ClientID:           "client-id",
		ClientSecret:       "client-secret",
		TunnelAllowedPorts: []int{port + 1}, // 不含实际端口
	}

	ts := newTunnelTestServer(t, cfg)

	_, err := client.DialTunnel(context.Background(), &client.Config{
		Server:       wsURL(ts),
		ClientID:     "client-id",
		ClientSecret: "client-secret",
	}, target)
	if err == nil {
		t.Fatalf("expected tunnel to be rejected")
	}

	tunnelErr, ok := err.(*client.TunnelError)
	if !ok {
		t.Fatalf("expected TunnelError, got %T: %s", err, err)
	}

	if tunnelErr.Kind != entities.TunnelErrorTargetNotAllowed {
		t.Fatalf("expected kind %q, got %q: %s", entities.TunnelErrorTargetNotAllowed, tunnelErr.Kind, tunnelErr.Message)
	}
}

func TestTunnelDisabled(t *testing.T) {
	target, port, stopEcho := startEchoServer(t)
	defer stopEcho()

	cfg := &Config{
		ClientID:           "client-id",
		ClientSecret:       "client-secret",
		IsTunnelDisabled:   true,
		TunnelAllowedPorts: []int{port},
	}

	ts := newTunnelTestServer(t, cfg)

	_, err := client.DialTunnel(context.Background(), &client.Config{
		Server:       wsURL(ts),
		ClientID:     "client-id",
		ClientSecret: "client-secret",
	}, target)
	if err == nil {
		t.Fatalf("expected tunnel to be rejected when disabled")
	}

	tunnelErr, ok := err.(*client.TunnelError)
	if !ok {
		t.Fatalf("expected TunnelError, got %T: %s", err, err)
	}

	if tunnelErr.Kind != entities.TunnelErrorNotEnabled {
		t.Fatalf("expected kind %q, got %q: %s", entities.TunnelErrorNotEnabled, tunnelErr.Kind, tunnelErr.Message)
	}
}
