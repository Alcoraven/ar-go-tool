package longconn

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// Hijacking leaves the socket in the test's hands. All assertions run on the test goroutine.
func peer(t *testing.T) (Config, <-chan *websocket.Conn) {
	t.Helper()
	sockets := make(chan *websocket.Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up := websocket.Upgrader{}
		conn, err := up.Upgrade(w, r, nil)
		if err == nil {
			sockets <- conn
		}
	}))
	t.Cleanup(srv.Close)
	return Config{BotID: "demo", Secret: "test-only", Endpoint: "ws" + strings.TrimPrefix(srv.URL, "http")}, sockets
}

func recv[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for test event")
	}
	var zero T
	return zero
}

func read(t *testing.T, p *websocket.Conn, cmd string) frame {
	t.Helper()
	p.SetReadDeadline(time.Now().Add(3 * time.Second))
	var f frame
	if err := p.ReadJSON(&f); err != nil {
		t.Fatal(err)
	}
	if f.Cmd != cmd || f.Headers.ReqID == "" {
		t.Fatalf("unexpected command %s", f.Cmd)
	}
	return f
}

func write(t *testing.T, p *websocket.Conn, v any) {
	t.Helper()
	p.SetWriteDeadline(time.Now().Add(3 * time.Second))
	if err := p.WriteJSON(v); err != nil {
		t.Fatal(err)
	}
}

func confirm(t *testing.T, p *websocket.Conn, id string, code int) {
	t.Helper()
	write(t, p, frame{Headers: headers{ReqID: id}, ErrCode: &code})
}

func connected(t *testing.T, interval time.Duration) (*Client, *websocket.Conn) {
	t.Helper()
	cfg, sockets := peer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan *Client, 1)
	go func() { c, _ := dial(ctx, cfg, interval); ready <- c }()
	p := recv(t, sockets)
	t.Cleanup(func() { p.Close() })
	auth := read(t, p, "aibot_subscribe")
	if !strings.Contains(string(auth.Body), `"bot_id":"demo"`) || !strings.Contains(string(auth.Body), `"secret":"test-only"`) {
		t.Fatal("bad subscription")
	}
	confirm(t, p, auth.Headers.ReqID, 0)
	c := recv(t, ready)
	if c == nil {
		t.Fatal("subscription failed")
	}
	t.Cleanup(func() { c.Close() })
	return c, p
}

func TestCorrelateOutOfOrderAndClose(t *testing.T) {
	c, p := connected(t, time.Hour)
	reply := func(id string) <-chan error {
		result := make(chan error, 1)
		go func() { result <- c.Reply(context.Background(), id, "ok") }()
		return result
	}
	a := reply("a")
	read(t, p, "aibot_respond_msg")
	b := reply("b")
	read(t, p, "aibot_respond_msg")
	if err := c.Reply(context.Background(), "a", "duplicate"); err == nil {
		t.Fatal("duplicate in flight")
	}
	write(t, p, frame{Headers: headers{ReqID: "b"}}) // missing errcode is not success
	confirm(t, p, "unrelated", 0)
	confirm(t, p, "b", 846606)
	confirm(t, p, "a", 0)
	var api *APIError
	if err := recv(t, b); !errors.As(err, &api) || api.Code != 846606 {
		t.Fatalf("wrong rejected response: %v", err)
	}
	if err := recv(t, a); err != nil {
		t.Fatal(err)
	}
	pending := reply("c")
	read(t, p, "aibot_respond_msg")
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if err := recv(t, pending); !errors.Is(err, ErrClosed) {
		t.Fatalf("close: %v", err)
	}
	recv(t, c.Done())
}

func TestTimeoutAndLateACK(t *testing.T) {
	c, p := connected(t, time.Hour)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- c.Reply(ctx, "slow", "demo") }()
	read(t, p, "aibot_respond_msg")
	if err := recv(t, result); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout: %v", err)
	}
	c.mu.Lock()
	count := len(c.pending)
	c.mu.Unlock()
	if count != 0 {
		t.Fatal("leaked waiter")
	}
	confirm(t, p, "slow", 0)
	go func() { result <- c.Reply(context.Background(), "next", "demo") }()
	read(t, p, "aibot_respond_msg")
	confirm(t, p, "next", 846607)
	var api *APIError
	if !errors.As(recv(t, result), &api) || api.Code != 846607 {
		t.Fatal("late ack misrouted")
	}
}

func TestHeartbeatAndOverload(t *testing.T) {
	c, p := connected(t, 90*time.Millisecond)
	first := read(t, p, "ping")
	// A full callback queue cannot hold up the sole ACK reader.
	cb := map[string]any{"cmd": "aibot_msg_callback", "headers": headers{"test"},
		"body": map[string]any{"aibotid": "demo", "msgid": "m", "msgtype": "text", "chattype": "single", "from": map[string]string{"userid": "u"}, "text": map[string]string{"content": "hi"}}}
	for i := 0; i <= cap(c.callbacks); i++ {
		write(t, p, cb)
	}
	confirm(t, p, first.Headers.ReqID, 0)
	next := read(t, p, "ping")
	if next.Headers.ReqID == first.Headers.ReqID || c.Dropped() != 1 {
		t.Fatal("bad heartbeat or queue")
	}
	confirm(t, p, next.Headers.ReqID, 846609)
	recv(t, c.Done())
	var api *APIError
	if !errors.As(c.Err(), &api) || api.Code != 846609 {
		t.Fatalf("heartbeat: %v", c.Err())
	}
}

func TestSubscriptionCanceledOrRejected(t *testing.T) {
	for _, code := range []int{0, 853000} {
		cfg, sockets := peer(t)
		ctx, cancel := context.WithCancel(context.Background())
		result := make(chan error, 1)
		go func() {
			c, err := Dial(ctx, cfg)
			if c != nil {
				c.Close()
			}
			result <- err
		}()
		p := recv(t, sockets)
		auth := read(t, p, "aibot_subscribe")
		if code == 0 {
			cancel()
		} else {
			confirm(t, p, auth.Headers.ReqID, code)
			p.Close() // rejection followed immediately by EOF
		}
		err := recv(t, result)
		cancel()
		p.Close()
		var api *APIError
		if code == 0 && !errors.Is(err, context.Canceled) || code != 0 && (!errors.As(err, &api) || api.Code != code) {
			t.Fatalf("subscription result: %v", err)
		}
	}
}
