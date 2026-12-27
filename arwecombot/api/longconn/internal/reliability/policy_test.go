package reliability

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDedupRoutes(t *testing.T) {
	var d Dedup
	start := time.Unix(1, 0)
	var tried []Route
	send := func(offset time.Duration, ok Route) {
		now := start.Add(offset)
		want := start
		if offset >= 10*time.Minute {
			want = now
		}
		d.Deliver("msg", now, Callback|Channel, func(r Route, first time.Time) bool {
			if first != want {
				t.Fatalf("offset=%s route=%d first=%v want=%v", offset, r, first, want)
			}
			tried = append(tried, r)
			return ok&r != 0
		})
	}
	send(0, 0)
	send(time.Minute, Channel)
	send(9*time.Minute, Callback)
	send(10*time.Minute-1, Callback|Channel)
	send(10*time.Minute, Callback|Channel)
	want := []Route{Callback, Channel, Callback, Channel, Callback, Callback, Channel}
	if len(tried) != len(want) {
		t.Fatal(tried)
	}
	for i, v := range tried {
		if v != want[i] {
			t.Fatal(tried)
		}
	}
	d.Clean(start.Add(20 * time.Minute))
	if len(d.seen) != 0 {
		t.Fatal("not cleaned")
	}
}
func TestSlidingWindows(t *testing.T) {
	var l Limiter
	start := time.Unix(1, 0)
	a, b := Target{1, "same"}, Target{2, "same"}
	for i := 0; i < 29; i++ {
		if !l.Available(a, start) || !l.Allow(a, start) {
			t.Fatal(i)
		}
	}
	for i := 0; i < 100; i++ {
		if !l.Available(a, start) {
			t.Fatal("preflight consumed quota")
		}
	}
	var n atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if l.Allow(a, start) {
				n.Add(1)
			}
		}()
	}
	wg.Wait()
	if n.Load() != 1 || l.Available(a, start.Add(time.Minute-1)) || !l.Available(a, start.Add(time.Minute)) || l.Allow(a, start.Add(time.Minute-1)) || !l.Allow(b, start) {
		t.Fatal(n.Load())
	}
	for i := 30; i < 1000; i++ {
		if !l.Allow(a, start.Add(time.Duration(i/30)*time.Minute)) {
			t.Fatal(i)
		}
	}
	if l.Available(a, start.Add(time.Hour-1)) || !l.Available(a, start.Add(time.Hour)) || l.Allow(a, start.Add(time.Hour-1)) || !l.Allow(a, start.Add(time.Hour)) {
		t.Fatal("hour")
	}
	l.Clean(start.Add(2 * time.Hour))
	if len(l.times) != 0 {
		t.Fatal("not cleaned")
	}
}
func TestRetry(t *testing.T) {
	for i, v := range []time.Duration{500, 1000, 2000, 4000, 5000, 5000} {
		if d, ok := Retry(true, false, i, 6); !ok || d != v*time.Millisecond {
			t.Fatal(i, d, ok)
		}
	}
	for _, test := range []struct {
		temp, started bool
		used, limit   int
	}{{false, false, 0, 3}, {true, true, 0, 3}, {true, false, 3, 3}, {true, false, 0, 0}} {
		if _, ok := Retry(test.temp, test.started, test.used, test.limit); ok {
			t.Fatal(test)
		}
	}
}
