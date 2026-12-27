package longconn

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestReconnectSequence(t *testing.T) {
	m := mockServer(t)
	c := newTestClient(t, m, WithReconnectInterval(5*time.Millisecond, 15*time.Millisecond))
	var events []string
	recovered := make(chan LifecycleEvent, 1)
	check(t, c.OnConnected(func(e LifecycleEvent) { events = append(events, "up") }))
	check(t, c.OnDisconnected(func(e LifecycleEvent) { events = append(events, "down") }))
	check(t, c.OnReconnecting(func(e LifecycleEvent) { events = append(events, fmt.Sprintf("try%d", e.Attempt)) }))
	check(t, c.OnReconnectFailed(func(e LifecycleEvent) { events = append(events, fmt.Sprintf("failed%d:%v", e.Attempt, e.NextDelay)) }))
	check(t, c.OnReconnected(func(e LifecycleEvent) { events = append(events, "back"); recovered <- e }))
	p := dialTest(t, c, m)
	c.mu.Lock()
	old := c.current
	c.mu.Unlock()
	p.Close()
	for i := 0; i < 2; i++ {
		in := m.next(t, cmdSubscribe)
		old.stop(ErrClosed)
		if c.Status() != ClientReconnecting {
			t.Fatal(c.Status())
		}
		mustIs(t, c.Dial(context.Background()), ErrReconnecting)
		in.Close()
	}
	in := m.next(t, cmdSubscribe)
	replyACK(old, in.Headers.ReqID, 401)
	check(t, in.ack(0, nil))
	e := take(t, recovered)
	if e.Downtime <= 0 || e.Attempt != 3 || c.TotalReconnectCount() != 3 || c.ReconnectCount() != 0 || !c.Connected() {
		t.Fatal(e, c.Status())
	}
	c.Close()
	check(t, c.Wait(context.Background()))
	if got := strings.Join(events, ","); got != "up,down,try1,failed1:10ms,try2,failed2:15ms,try3,back" {
		t.Fatal(got)
	}
	if doubled(1<<62, 1<<63-1) != 1<<63-1 {
		t.Fatal("overflow")
	}
}

func requirePlatformCode(t *testing.T, err error, code int) {
	t.Helper()
	var api *APIError
	if !errors.As(err, &api) || api.Code != code {
		t.Fatalf("got %v, want platform code %d", err, code)
	}
}

func TestReconnectSubscriptionErrors(t *testing.T) {
	const network = -9999 // 关闭模拟连接，不回平台应答
	for _, tc := range []struct {
		name   string
		limit  int
		rounds [][]int
	}{
		{"recover", 0, [][]int{{-1, 0}}},
		{"busy_limit", 0, [][]int{{-1, -1, -1, -1}}},
		{"round_limit", 3, [][]int{{-1, -1, -1}}},
		{"network_then_busy", 3, [][]int{{network, -1, -1}}},
		{"network_breaks_streak", 0, [][]int{{-1, -1, -1, network, -1, -1, -1, 0}}},
		{"success_resets_streak", 4, [][]int{{-1, -1, -1, 0}, {-1, -1, -1, 0}}},
		{"bad_credentials", 0, [][]int{{853000}}},
		{"disabled", 0, [][]int{{846601}}},
		{"unknown", 0, [][]int{{432101}}},
		{"busy_then_denied", 0, [][]int{{-1, 853000}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := mockServer(t)
			opts := []Option{WithReconnectInterval(time.Millisecond, 4*time.Millisecond)}
			if tc.limit > 0 {
				opts = append(opts, WithMaxReconnectAttempts(tc.limit))
			}
			c := newTestClient(t, m, opts...)
			try, failed := make(chan LifecycleEvent, 16), make(chan LifecycleEvent, 16)
			back, closed := make(chan LifecycleEvent, 2), make(chan LifecycleEvent, 1)
			check(t, c.OnReconnecting(func(e LifecycleEvent) { try <- e }))
			check(t, c.OnReconnectFailed(func(e LifecycleEvent) { failed <- e }))
			check(t, c.OnReconnected(func(e LifecycleEvent) { back <- e }))
			check(t, c.OnClosed(func(e LifecycleEvent) { closed <- e }))
			p := dialTest(t, c, m)
			var total uint64
			for _, codes := range tc.rounds {
				check(t, p.Close())
				for i, code := range codes {
					total++
					if e := take(t, try); e.Attempt != i+1 {
						t.Fatal("attempt", e)
					}
					in := m.next(t, cmdSubscribe)
					if code == network {
						check(t, in.Close())
					} else {
						check(t, in.ack(code, nil))
					}
					if code == 0 {
						p = in.peer
						if e := take(t, back); e.Attempt != i+1 || !c.Connected() || c.ReconnectCount() != 0 {
							t.Fatal("recovery", e, c.ReconnectCount())
						}
						continue
					}
					e := take(t, failed)
					if code == network {
						var api *APIError
						if e.Err == nil || errors.As(e.Err, &api) {
							t.Fatal("network cause", e)
						}
					} else {
						requirePlatformCode(t, e.Err, code)
					}
					last := i+1 == len(codes)
					delay := 4 * time.Millisecond
					if last {
						delay = 0
					} else if i == 0 {
						delay = 2 * time.Millisecond
					}
					if e.Attempt != i+1 || e.NextDelay != delay {
						t.Fatalf("failure=%+v want attempt=%d delay=%v", e, i+1, delay)
					}
					if last {
						requirePlatformCode(t, take(t, closed).Err, code)
						requirePlatformCode(t, c.Err(), code)
					}
				}
				if c.TotalReconnectCount() != total || len(m.recv) != 0 {
					t.Fatal("unexpected attempts", c.TotalReconnectCount(), total)
				}
			}
		})
	}
}

func TestManualDialBusy(t *testing.T) {
	m := mockServer(t)
	c := newTestClient(t, m, WithReconnectInterval(time.Millisecond, time.Millisecond))
	dial := async(func() error { return c.Dial(context.Background()) })
	check(t, m.next(t, cmdSubscribe).ack(-1, nil))
	requirePlatformCode(t, take(t, dial), -1)
	if c.Status() != ClientInitialized || c.TotalReconnectCount() != 0 {
		t.Fatal(c.Status(), c.TotalReconnectCount())
	}
	dialTest(t, c, m)
	send := async(func() SendResult { return c.ReplyMarkdown(context.Background(), original("r"), "hello") })
	check(t, m.next(t, cmdReply).ack(-1, nil))
	requirePlatformCode(t, take(t, send).Err, -1)
	fence(t, c, m)
	if !c.Connected() || c.TotalReconnectCount() != 0 {
		t.Fatal(c.Status(), c.TotalReconnectCount())
	}
}

func TestStopReconnect(t *testing.T) {
	for _, mode := range []string{"disabled", "replaced", "exhausted", "auth", "close"} {
		t.Run(mode, func(t *testing.T) {
			m := mockServer(t)
			d := 2 * time.Millisecond
			if mode == "close" {
				d = time.Hour
			}
			c := newTestClient(t, m, WithAutoReconnect(mode != "disabled"), WithMaxReconnectAttempts(2), WithReconnectInterval(d, d))
			down := make(chan LifecycleEvent, 1)
			check(t, c.OnDisconnected(func(e LifecycleEvent) { down <- e }))
			p := dialTest(t, c, m)
			if mode == "replaced" {
				check(t, p.send(map[string]any{"cmd": cmdEvent, "body": map[string]any{"aibotid": "bot", "event": map[string]string{"eventtype": "disconnected_event"}}}))
			} else {
				p.Close()
			}
			take(t, down)
			want := 0
			switch mode {
			case "exhausted":
				m.next(t, cmdSubscribe).Close()
				m.next(t, cmdSubscribe).Close()
				want = 2
			case "auth":
				check(t, m.next(t, cmdSubscribe).ack(401, nil))
				want = 1
			case "close":
				check(t, c.Close())
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			check(t, c.Wait(ctx))
			if c.Status() != ClientClosed || c.TotalReconnectCount() != uint64(want) || (c.Err() == nil) != (mode == "close") {
				t.Fatal(c.Status(), c.TotalReconnectCount(), c.Err())
			}
			if mode == "replaced" {
				mustIs(t, c.Err(), ErrReplaced)
			}
			var api *APIError
			if mode == "auth" && !errors.As(c.Err(), &api) {
				t.Fatal(c.Err())
			}
		})
	}
}

func TestHeartbeatConsecutiveFailure(t *testing.T) {
	m := mockServer(t)
	c := newTestClient(t, m, WithHeartbeatInterval(15*time.Millisecond), WithHeartbeatACKTimeout(60*time.Millisecond), WithAutoReconnect(false))
	dialTest(t, c, m)
	m.next(t, cmdPing)
	check(t, m.next(t, cmdPing).ack(0, nil))
	m.next(t, cmdPing)
	m.next(t, cmdPing)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	check(t, c.Wait(ctx))
	mustIs(t, c.Err(), ErrACKTimeout)
}

func TestReplacementDuringSubscription(t *testing.T) {
	for _, order := range []string{"before", "after", "foreign"} {
		t.Run(order, func(t *testing.T) {
			m := mockServer(t)
			c := newTestClient(t, m, WithMaxReconnectAttempts(2), WithReconnectInterval(time.Millisecond, time.Millisecond))
			q, err := c.Callbacks()
			check(t, err)
			check(t, dialTest(t, c, m).Close())
			sub := m.next(t, cmdSubscribe)
			pushReplaced := func(id string) {
				sub.push(t, cmdEvent, "replace", map[string]any{"aibotid": id, "event": map[string]string{"eventtype": "disconnected_event"}})
			}
			sub.push(t, cmdMessage, "early", textBody("early"))
			if order == "foreign" {
				pushReplaced("another")
				pushReplaced("")
				check(t, sub.ack(0, nil))
				pushReplaced("another")
				sub.push(t, cmdMessage, "ready", textBody("ready"))
				if take(t, q).Base().MsgID != "ready" || !c.Connected() {
					t.Fatal("wrong bot or early delivery")
				}
				return
			}
			if order == "after" {
				check(t, sub.ack(0, nil))
			}
			pushReplaced("bot")
			select {
			case in := <-m.recv:
				t.Fatalf("unexpected new request %s", in.Cmd)
			case <-c.closed:
			case <-time.After(3 * time.Second):
				t.Fatal("replacement did not terminate reconnect")
			}
			mustIs(t, c.Err(), ErrReplaced)
			if c.TotalReconnectCount() != 1 || len(q) != 0 || len(m.recv) != 0 {
				t.Fatal("extra attempt or early callback")
			}
		})
	}
}
