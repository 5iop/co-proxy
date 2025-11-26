package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/textproto"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/proxy"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func TestAuthorizeAndDialerDirect(t *testing.T) {
	app := newTestApp(t)

	user, dialer, err := app.authorizeAndDialer("alice", "secret")
	if err != nil {
		t.Fatalf("authorize: %v", err)
	}
	if user.Username != "alice" {
		t.Fatalf("unexpected user: %+v", user)
	}
	if dialer != proxy.Direct {
		t.Fatalf("expected base dialer for direct backend")
	}

	if _, _, err := app.authorizeAndDialer("alice", "wrong"); err == nil {
		t.Fatalf("expected password mismatch error")
	}
}

func TestDialerForUserUnsupported(t *testing.T) {
	app := newTestApp(t)
	u := &UserBackend{Username: "bob", BackendType: "unknown"}
	if _, err := app.dialerForUser(u); err == nil {
		t.Fatalf("expected unsupported backend error")
	}
}

func TestReadSocks5Credentials(t *testing.T) {
	buf := []byte{0x01, 0x03, 'u', 's', 'r', 0x04, 'p', 'a', 's', 's'}
	username, password, err := readSocks5Credentials(bufio.NewReader(bytes.NewReader(buf)))
	if err != nil {
		t.Fatalf("read creds: %v", err)
	}
	if username != "usr" || password != "pass" {
		t.Fatalf("unexpected creds: %s/%s", username, password)
	}
}

func TestExitIPStateRefreshOnce(t *testing.T) {
	stub := &stubRoundTripper{}
	state := &ExitIPState{
		APIList:    []string{"http://a", "http://b"},
		Interval:   time.Second,
		httpClient: &http.Client{Transport: stub, Timeout: 2 * time.Second},
	}
	state.refreshOnce(context.Background())
	if state.IP != "1.2.3.4" {
		t.Fatalf("expected IP set, got %q", state.IP)
	}
	if state.Source != "http://b" {
		t.Fatalf("expected source fallback to second API, got %s", state.Source)
	}
	if state.LastError != "" {
		t.Fatalf("expected no last error, got %s", state.LastError)
	}
	if state.CheckedAt.IsZero() {
		t.Fatalf("expected CheckedAt set")
	}
}

func TestHTTPProxyForward(t *testing.T) {
	app := newTestApp(t)
	resBody := []byte("proxied")
	dialer := &stubDialer{
		factory: func(network, addr string) (net.Conn, error) {
			c1, c2 := net.Pipe()
			go func() {
				defer c2.Close()
				r := bufio.NewReader(c2)
				req, err := http.ReadRequest(r)
				if err != nil {
					t.Errorf("server read: %v", err)
					return
				}
				if req.Host != "example.com" {
					t.Errorf("expected host example.com, got %s", req.Host)
				}
				resp := http.Response{
					StatusCode: 200,
					Proto:      "HTTP/1.1",
					ProtoMajor: 1, ProtoMinor: 1,
					Body:          io.NopCloser(bytes.NewReader(resBody)),
					ContentLength: int64(len(resBody)),
				}
				_ = resp.Write(c2)
			}()
			return c1, nil
		},
	}
	app.baseDialer = dialer

	server, client := net.Pipe()
	go app.handleHTTP(bufio.NewReader(server), server)

	req := "GET http://example.com/hello HTTP/1.1\r\nHost: example.com\r\nProxy-Authorization: Basic " + basic("alice", "secret") + "\r\n\r\n"
	if _, err := client.Write([]byte(req)); err != nil {
		t.Fatalf("client write: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(client), nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != string(resBody) {
		t.Fatalf("unexpected body: %s", string(body))
	}
	if dialer.lastAddr != "example.com:80" {
		t.Fatalf("expected dial target example.com:80, got %s", dialer.lastAddr)
	}
}

func TestHTTPProxyConnect(t *testing.T) {
	app := newTestApp(t)
	done := make(chan struct{})
	dialer := &stubDialer{
		factory: func(network, addr string) (net.Conn, error) {
			c1, c2 := net.Pipe()
			appTarget := addr
			if appTarget != "example.com:443" {
				t.Errorf("expected target example.com:443, got %s", appTarget)
			}
			go func() {
				defer close(done)
				defer c2.Close()
				buf := make([]byte, 4)
				if _, err := io.ReadFull(c2, buf); err != nil {
					t.Errorf("remote read: %v", err)
					return
				}
				if string(buf) != "ping" {
					t.Errorf("expected ping, got %s", string(buf))
				}
			}()
			return c1, nil
		},
	}
	app.baseDialer = dialer
	server, client := net.Pipe()
	go app.handleHTTP(bufio.NewReader(server), server)

	req := "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\nProxy-Authorization: Basic " + basic("alice", "secret") + "\r\n\r\n"
	if _, err := client.Write([]byte(req)); err != nil {
		t.Fatalf("client write: %v", err)
	}
	tp := textproto.NewReader(bufio.NewReader(client))
	line, err := tp.ReadLine()
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	if !strings.Contains(line, "200") {
		t.Fatalf("expected 200, got %s", line)
	}
	// skip remaining headers blank line
	for {
		l, _ := tp.ReadLine()
		if l == "" {
			break
		}
	}
	if _, err := client.Write([]byte("ping")); err != nil {
		t.Fatalf("write tunnel: %v", err)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatalf("timeout waiting for remote read")
	}
}

func TestSocks5Flow(t *testing.T) {
	app := newTestApp(t)
	dialer := &stubDialer{
		factory: func(network, addr string) (net.Conn, error) {
			c1, c2 := net.Pipe()
			go func() {
				time.Sleep(20 * time.Millisecond)
				c2.Close()
			}()
			return c1, nil
		},
	}
	app.baseDialer = dialer

	server, client := net.Pipe()
	_ = server.SetDeadline(time.Now().Add(5 * time.Second))
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))
	go app.handleSocks5(bufio.NewReader(server), server)

	// greeting
	writeOrFail(t, client, []byte{0x05, 0x01, 0x02})
	resp := make([]byte, 2)
	readOrFail(t, client, resp)
	if !bytes.Equal(resp, []byte{0x05, 0x02}) {
		t.Fatalf("unexpected greeting resp %v", resp)
	}
	// auth
	authMsg := []byte{0x01, 0x05, 'a', 'l', 'i', 'c', 'e', 0x06, 's', 'e', 'c', 'r', 'e', 't'}
	writeOrFail(t, client, authMsg)
	readOrFail(t, client, resp) // auth status
	if resp[1] != 0x00 {
		t.Fatalf("auth failed")
	}
	// request to example.com:80
	host := "example.com"
	port := []byte{0x00, 0x50} // 80
	req := append([]byte{0x05, 0x01, 0x00, 0x03, byte(len(host))}, []byte(host)...)
	req = append(req, port...)
	writeOrFail(t, client, req)
	reply := make([]byte, 10)
	readOrFail(t, client, reply[:4])
	if reply[1] != 0x00 {
		t.Fatalf("connect failed code %d", reply[1])
	}
	// remaining addr/port
	readOrFail(t, client, reply[4:6])
	if dialer.lastAddr != "example.com:80" {
		t.Fatalf("expected dial target example.com:80, got %s", dialer.lastAddr)
	}
}

func TestSocks4aFlow(t *testing.T) {
	app := newTestApp(t)
	dialer := &stubDialer{
		factory: func(network, addr string) (net.Conn, error) {
			c1, c2 := net.Pipe()
			go func() {
				time.Sleep(20 * time.Millisecond)
				c2.Close()
			}()
			return c1, nil
		},
	}
	app.baseDialer = dialer
	server, client := net.Pipe()
	_ = server.SetDeadline(time.Now().Add(5 * time.Second))
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))
	go app.handleSocks4a(bufio.NewReader(server), server)

	// build request
	var buf bytes.Buffer
	buf.Write([]byte{0x04, 0x01})
	buf.Write([]byte{0x00, 0x50})           // port 80
	buf.Write([]byte{0x00, 0x00, 0x0, 0x1}) // fake ip triggers domain
	buf.WriteString("alice:secret")
	buf.WriteByte(0x00)
	buf.WriteString("example.com")
	buf.WriteByte(0x00)
	writeOrFail(t, client, buf.Bytes())

	resp := make([]byte, 8)
	readOrFail(t, client, resp)
	if resp[1] != 0x5A {
		t.Fatalf("socks4a not granted %v", resp)
	}
	if dialer.lastAddr != "example.com:80" {
		t.Fatalf("expected dial target example.com:80, got %s", dialer.lastAddr)
	}
}

func newTestApp(t *testing.T) *App {
	t.Helper()
	db := initTestDB(t)
	if err := db.Create(&UserBackend{Username: "alice", Password: "secret"}).Error; err != nil {
		t.Fatalf("seed: %v", err)
	}
	return &App{db: db, baseDialer: proxy.Direct, backends: defaultBackendRegistry()}
}

type stubDialer struct {
	lastAddr string
	factory  func(network, addr string) (net.Conn, error)
}

func (s *stubDialer) Dial(network, addr string) (net.Conn, error) {
	s.lastAddr = addr
	if s.factory != nil {
		return s.factory(network, addr)
	}
	c1, _ := net.Pipe()
	return c1, nil
}

func basic(user, pass string) string {
	return base64.StdEncoding.EncodeToString([]byte(user + ":" + pass))
}

func readOrFail(t *testing.T, conn net.Conn, buf []byte) {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatalf("read: %v", err)
	}
}

func writeOrFail(t *testing.T, conn net.Conn, buf []byte) {
	t.Helper()
	if err := conn.SetWriteDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	if _, err := conn.Write(buf); err != nil {
		t.Fatalf("write: %v", err)
	}
}

type stubRoundTripper struct {
	calls int
}

func (s *stubRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	s.calls++
	if s.calls == 1 {
		return nil, errors.New("boom")
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(bytes.NewBufferString("1.2.3.4")),
	}, nil
}

func initTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	id := atomic.AddInt64(&dbCounter, 1)
	dsn := fmt.Sprintf("file:testdb_%d?mode=memory&cache=shared", id)
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := db.AutoMigrate(&UserBackend{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

var dbCounter int64
