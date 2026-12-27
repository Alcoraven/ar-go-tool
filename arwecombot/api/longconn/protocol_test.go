package longconn

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// 测试线程决定每帧何时应答、拒绝或断线。退出时显式回收已升级的连接。
type mockQW struct {
	url  string
	recv chan incoming
	stop chan struct{}
}
type peer struct {
	*websocket.Conn
	mu sync.Mutex
}
type incoming struct {
	frame
	*peer
}

func mockServer(t *testing.T) *mockQW {
	t.Helper()
	m := &mockQW{recv: make(chan incoming, 256), stop: make(chan struct{})}
	var readers sync.WaitGroup
	var mu sync.Mutex
	var peers []*peer
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		select {
		case <-m.stop:
			mu.Unlock()
			return
		default:
		}
		c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			mu.Unlock()
			return
		}
		p := &peer{Conn: c}
		peers = append(peers, p)
		readers.Add(1)
		mu.Unlock()
		defer readers.Done()
		defer c.Close()
		for {
			var f frame
			if c.ReadJSON(&f) != nil {
				return
			}
			select {
			case m.recv <- incoming{f, p}:
			case <-m.stop:
				return
			}
		}
	}))
	m.url = "ws" + strings.TrimPrefix(srv.URL, "http")
	t.Cleanup(func() {
		close(m.stop)
		srv.Close()
		mu.Lock()
		for _, p := range peers {
			p.Close()
		}
		mu.Unlock()
		readers.Wait()
	})
	return m
}

func (p *peer) send(v any) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	_ = p.SetWriteDeadline(time.Now().Add(3 * time.Second))
	return p.WriteJSON(v)
}

func (in incoming) ack(code int, body any) error {
	return in.send(map[string]any{"headers": in.Headers, "errcode": code, "errmsg": "test response", "body": body})
}

func take[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v, ok := <-ch:
		if !ok {
			t.Fatal("channel closed")
		}
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timed out")
	}
	var zero T
	return zero
}
func async[T any](fn func() T) <-chan T { ch := make(chan T, 1); go func() { ch <- fn() }(); return ch }
func (m *mockQW) next(t *testing.T, cmd string) incoming {
	t.Helper()
	in := take(t, m.recv)
	if in.Cmd != cmd || in.Headers.ReqID == "" {
		t.Fatalf("want %s, received %+v", cmd, in.frame)
	}
	return in
}
func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func decode[T any](t *testing.T, data []byte) T {
	t.Helper()
	var v T
	check(t, json.Unmarshal(data, &v))
	return v
}

func TestProtocolScript(t *testing.T) {
	m := mockServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.DefaultDialer.DialContext(ctx, m.url, nil)
	check(t, err)
	defer c.Close()
	for _, id := range []string{"a", "b", "ignored"} {
		b, err := encode(cmdPing, id, nil)
		check(t, err)
		check(t, c.WriteMessage(websocket.TextMessage, b))
	}
	a, b := m.next(t, cmdPing), m.next(t, cmdPing)
	ignored := m.next(t, cmdPing)
	check(t, b.ack(0, map[string]int{"n": 2}))
	check(t, a.ack(401, nil))
	for _, id := range []string{"b", "a"} {
		var f frame
		check(t, c.ReadJSON(&f))
		if !f.isACK() || f.Headers.ReqID != id || (id == "a") != (f.apiError() != nil) {
			t.Fatal(f)
		}
	}
	check(t, ignored.Close())
	if _, _, err := c.ReadMessage(); err == nil {
		t.Fatal("expected disconnect without ACK")
	}
}
