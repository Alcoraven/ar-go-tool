package longconn

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestWorkerLimit(t *testing.T) {
	m := mockServer(t)
	c := newTestClient(t, m)
	entered := make(chan bool, 30)
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	var n, peak, finished atomic.Int32
	check(t, c.OnText(func(c *Client, msg *TextMessage) error {
		active := n.Add(1)
		for {
			p := peak.Load()
			if p >= active || peak.CompareAndSwap(p, active) {
				break
			}
		}
		entered <- true
		return nil
	}))
	check(t, c.OnText(func(c *Client, msg *TextMessage) error {
		<-release
		n.Add(-1)
		finished.Add(1)
		return nil
	}))
	p := dialTest(t, c, m)
	for i := 0; i < 30; i++ {
		id := fmt.Sprint(i)
		p.push(t, cmdMessage, id, textBody(id))
	}
	for i := 0; i < 20; i++ {
		take(t, entered)
	}
	fence(t, c, m)
	if len(c.queue) != 10 || peak.Load() != 20 {
		t.Fatal(len(c.queue), peak.Load())
	}
	c.Close()
	close(release)
	check(t, c.Wait(context.Background()))
	if peak.Load() != 20 || finished.Load() != 30 {
		t.Fatal(peak.Load(), finished.Load())
	}
}

func TestSessionRace(t *testing.T) {
	for i := 0; i < 100; i++ {
		ready := make(chan bool, 1)
		s := newSession(1, &fakeSocket{t: t, write: func(frame) error { ready <- true; return nil }}, defaults())
		ctx, cancel := context.WithCancel(context.Background())
		ch := async(func() outcome { return s.send(ctx, request{id: "id", reusable: true}) })
		take(t, ready)
		var wg sync.WaitGroup
		wg.Add(3)
		go func() { defer wg.Done(); replyACK(s, "id", 0) }()
		go func() { defer wg.Done(); cancel() }()
		go func() { defer wg.Done(); s.stop(ErrClosed) }()
		wg.Wait()
		err := take(t, ch).err
		if err != nil && (!errors.Is(err, ErrUnconfirmed) || (!errors.Is(err, ErrClosed) && !errors.Is(err, context.Canceled))) {
			t.Fatal(err)
		}
		if len(s.pending) != 0 || len(s.write) != 0 {
			t.Fatal("request not released")
		}
	}
}

func TestWriteFailurePreservesCause(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cause := errors.New("network write error")
	s := newSession(1, &fakeSocket{t: t, write: func(frame) error { cancel(); return cause }}, defaults())
	mustIs(t, s.send(ctx, request{id: "id"}).err, ErrUnconfirmed, context.Canceled, cause)
}

// 只统计本包持有的后台循环，避开 httptest 和其他包启动的运行时协程。
func runningWorkers() int {
	buf := make([]byte, 2<<20)
	n := runtime.Stack(buf, true)
	trace := string(buf[:n])
	count := 0
	for _, fn := range []string{"(*Client).runLifecycle(", "(*Client).runErrors(", "(*Client).manage(", "(*Client).readLoop(", "(*Client).cleanRecords(", "(*Client).process(", "(*session).heartbeat("} {
		count += strings.Count(trace, "/longconn."+fn)
	}
	return count
}

func TestDrainReleasesWorkers(t *testing.T) {
	before := runningWorkers()
	m := mockServer(t)
	for i := 0; i < 12; i++ {
		c := newTestClient(t, m, WithCallbackConcurrency(2))
		check(t, c.OnText(func(*Client, *TextMessage) error { return nil }))
		p := dialTest(t, c, m)
		p.push(t, cmdMessage, "id", textBody("id"))
		fence(t, c, m)
		c.mu.Lock()
		s := c.current
		c.mu.Unlock()
		if i == 0 && runningWorkers() <= before {
			t.Fatal("worker check not active")
		}
		check(t, c.Close())
		check(t, c.Wait(context.Background()))
		if len(s.pending) != 0 || len(c.queue) != 0 || len(c.errors) != 0 || len(c.slots) != 0 {
			t.Fatal("work remained")
		}
	}
	deadline := time.Now().Add(time.Second)
	for runningWorkers() > before {
		if time.Now().After(deadline) {
			t.Fatal("worker loop leaked")
		}
		runtime.Gosched()
	}
}
