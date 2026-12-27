package longconn

import (
	"context"
	"errors"
	"runtime"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// 排队时旧连接还没有写出业务帧，恢复后仍应有首次尝试的机会。
func TestQueuedBatchSwitchesSession(t *testing.T) {
	for _, cancelWhileOffline := range []bool{false, true} {
		m := mockServer(t)
		c := newTestClient(t, m, WithMaxSendRetries(0), WithReconnectInterval(5*time.Millisecond, 5*time.Millisecond))
		p := dialTest(t, c, m)
		c.mu.Lock()
		old := c.current
		c.mu.Unlock()
		old.write <- struct{}{}
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		ch := batchCall(func() ([]SendResult, error) {
			return c.SendMarkdown(ctx, []ChatTarget{User("queued")}, "payload")
		})
		for {
			old.mu.Lock()
			queued := len(old.pending) == 1
			old.mu.Unlock()
			if queued {
				break
			}
			if ctx.Err() != nil {
				cancel()
				t.Fatal("request never queued")
			}
			runtime.Gosched()
		}
		check(t, p.Close())
		sub := m.next(t, cmdSubscribe)
		for len(c.slots) != 0 {
			if ctx.Err() != nil {
				cancel()
				t.Fatal("slot held during reconnect")
			}
			runtime.Gosched()
		}
		<-old.write
		if cancelWhileOffline {
			cancel()
			got := take(t, ch)
			check(t, got.err)
			mustIs(t, got.results[0].Err, context.Canceled)
			check(t, sub.ack(0, nil))
		} else {
			check(t, sub.ack(0, nil))
			in := m.next(t, cmdSend)
			if in.peer != sub.peer || len(c.slots) != 1 {
				t.Fatal("wrong session or slot count")
			}
			check(t, in.ack(0, nil))
			got := take(t, ch)
			cancel()
			check(t, got.err)
			check(t, got.results[0].Err)
			if in.Headers.ReqID != got.results[0].ReqID {
				t.Fatal("request ID changed")
			}
		}
		fence(t, c, m)
		if len(c.slots) != 0 || len(m.recv) != 0 {
			t.Fatal("extra send or slot leak")
		}
	}
}

// 在没有业务期限的 dispatch 中，第一次监听 Done 即抵达同 ID 排队点。
type queueSignal struct {
	context.Context
	waiting chan struct{}
}

func (q queueSignal) Done() <-chan struct{} {
	select {
	case q.waiting <- struct{}{}:
	default:
	}
	return q.Context.Done()
}

func TestQueuedReplyKeepsFirstAttemptAndCloseCause(t *testing.T) {
	m := mockServer(t)
	c := newTestClient(t, m, WithMaxSendRetries(0), WithReconnectInterval(time.Millisecond, time.Millisecond))
	p := dialTest(t, c, m)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	first := async(func() SendResult { return c.ReplyMarkdown(ctx, original("same"), "first") })
	m.next(t, cmdReply)
	wait := queueSignal{ctx, make(chan struct{}, 1)}
	target := User("u")
	second := async(func() outcome {
		return c.dispatch(wait, request{cmd: cmdReply, id: "same", reusable: true, body: markdownBody("second"), charge: &target}, false)
	})
	take(t, wait.waiting)
	check(t, p.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(1011, "maintenance"), time.Now().Add(time.Second)))
	err := take(t, first).Err
	mustIs(t, err, ErrUnconfirmed)
	var closeErr *websocket.CloseError
	if !errors.As(err, &closeErr) || closeErr.Code != 1011 {
		t.Fatalf("missing transport error: %v", err)
	}
	check(t, m.next(t, cmdSubscribe).ack(0, nil))
	in := m.next(t, cmdReply)
	body := decode[map[string]any](t, in.Body)
	if in.Headers.ReqID != "same" || body["markdown"].(map[string]any)["content"] != "second" {
		t.Fatal("resent first request")
	}
	check(t, in.ack(0, nil))
	check(t, take(t, second).err)
	fence(t, c, m)
	if len(m.recv) != 0 {
		t.Fatal("unexpected retransmission")
	}
}

func TestDisconnectIsolatesHeartbeatRejection(t *testing.T) {
	m := mockServer(t)
	c := newTestClient(t, m, WithAutoReconnect(false), WithHeartbeatInterval(30*time.Millisecond), WithHeartbeatFailureThreshold(1))
	dialTest(t, c, m)
	ch := async(func() SendResult { return c.ReplyMarkdown(context.Background(), original("req"), "data") })
	m.next(t, cmdReply)
	check(t, m.next(t, cmdPing).ack(401, nil))
	err := take(t, ch).Err
	mustIs(t, err, ErrUnconfirmed)
	var api *APIError
	if errors.As(err, &api) {
		t.Fatal("heartbeat error attributed to business request")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	check(t, c.Wait(ctx))
	if !errors.As(c.Err(), &api) || api.Code != 401 {
		t.Fatal("missing heartbeat cause", c.Err())
	}
}

func TestDisconnectIsolatesHeartbeatTimeout(t *testing.T) {
	m := mockServer(t)
	c := newTestClient(t, m, WithACKTimeout(4*time.Second), WithHeartbeatInterval(100*time.Millisecond),
		WithHeartbeatACKTimeout(50*time.Millisecond), WithHeartbeatFailureThreshold(1),
		WithReconnectInterval(time.Millisecond, time.Millisecond))
	down := make(chan LifecycleEvent, 1)
	back := make(chan LifecycleEvent, 1)
	check(t, c.OnDisconnected(func(e LifecycleEvent) { down <- e }))
	check(t, c.OnReconnected(func(e LifecycleEvent) { back <- e }))
	dialTest(t, c, m)
	ch := async(func() SendResult { return c.ReplyMarkdown(context.Background(), original("req"), "data") })
	m.next(t, cmdReply)
	m.next(t, cmdPing)
	err := take(t, ch).Err
	mustIs(t, err, ErrUnconfirmed)
	mustIs(t, err, errDisconnected)
	if errors.Is(err, ErrACKTimeout) {
		t.Fatal("heartbeat timeout attributed to business request", err)
	}
	mustIs(t, take(t, down).Err, ErrACKTimeout)
	check(t, m.next(t, cmdSubscribe).ack(0, nil))
	take(t, back)
	fence(t, c, m)
}
