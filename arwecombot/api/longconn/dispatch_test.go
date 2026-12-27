package longconn

import (
	"context"
	"errors"
	"testing"
	"time"
)

func fakeOnline(t *testing.T, s *session) *Client {
	c := notificationClient(t)
	c.mu.Lock()
	c.current = s
	c.status = ClientConnected
	c.signalLocked()
	c.mu.Unlock()
	t.Cleanup(func() { c.Close() })
	return c
}

func TestDispatchRateAndPrewrite(t *testing.T) {
	ctx := context.Background()
	w := &fakeSocket{t: t}
	s := newSession(1, w, defaults())
	c := fakeOnline(t, s)
	writes := 0
	w.write = func(f frame) error { writes++; replyACK(s, f.Headers.ReqID, 401); return nil }
	target := ChatTarget{SingleChat, "u"}
	r := request{id: "r", charge: &target}
	op, cancel := context.WithCancel(ctx)
	w.before = func() error { cancel(); return nil }
	mustIs(t, c.dispatch(op, r, false).err, context.Canceled)
	w.before = nil
	for i := 0; i < 30; i++ {
		var api *APIError
		if !errors.As(c.dispatch(ctx, r, false).err, &api) {
			t.Fatal(i)
		}
	}
	mustIs(t, c.dispatch(ctx, r, false).err, ErrRateLimited)
	if writes != 30 {
		t.Fatal(writes)
	}
	r.charge = nil
	c.dispatch(ctx, r, false)
	if writes != 31 {
		t.Fatal("exempt request blocked")
	}
}
func TestDispatchRetryOverlap(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	w := &fakeSocket{t: t, before: func() error { return errDisconnected }}
	s := newSession(1, w, defaults())
	c := fakeOnline(t, s)
	check(t, c.takeSlot(ctx))
	start := time.Now()
	ch := async(func() outcome { return c.dispatch(ctx, request{id: "r"}, true) })
	<-s.ctx.Done()
	// 退避 500ms，模拟连接恢复耗时 750ms。
	<-time.After(750 * time.Millisecond)
	if len(c.slots) != 0 {
		t.Fatal("retained slot while disconnected")
	}
	next := newSession(2, &fakeSocket{t: t}, defaults())
	next.ws.(*fakeSocket).write = func(f frame) error { replyACK(next, "r", 0); return nil }
	c.mu.Lock()
	c.current = next
	c.signalLocked()
	c.mu.Unlock()
	check(t, take(t, ch).err)
	if time.Since(start) > 1150*time.Millisecond || len(c.slots) != 0 {
		t.Fatal("serial waits or slot leak", time.Since(start))
	}
}
func TestDispatchRetriesLimited(t *testing.T) {
	for _, max := range []int{0, 1} {
		w := &fakeSocket{t: t, before: func() error { return errDisconnected }}
		s := newSession(1, w, defaults())
		c := fakeOnline(t, s)
		c.cfg.maxSendRetries = max
		ch := async(func() outcome { return c.dispatch(context.Background(), request{id: "r"}, false) })
		<-s.ctx.Done()
		s2 := newSession(2, w, defaults())
		c.mu.Lock()
		c.current = s2
		c.signalLocked()
		c.mu.Unlock()
		mustIs(t, take(t, ch).err, errDisconnected)
		if (s2.ctx.Err() != nil) != (max == 1) {
			t.Fatal("wrong attempts", max)
		}
	}
}
