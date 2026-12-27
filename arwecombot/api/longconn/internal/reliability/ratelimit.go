package reliability

import (
	"sync"
	"time"
)

type Target struct {
	Kind uint8
	ID   string
}

type Limiter struct {
	mu    sync.Mutex
	times map[Target][]time.Time
}

func prune(times []time.Time, now time.Time) []time.Time {
	for len(times) > 0 && now.Sub(times[0]) >= time.Hour {
		times = times[1:]
	}
	return times
}

func hasRoom(a []time.Time, now time.Time) bool {
	n := len(a)
	return n < 1000 && (n < 30 || now.Sub(a[n-30]) >= time.Minute)
}

// Available 仅作快速拒绝，不预留名额。写入前必须再调用 Allow。
func (l *Limiter) Available(key Target, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return hasRoom(prune(l.times[key], now), now)
}

// Allow 在写入开始前调用。两个滑动窗口共享至多 1000 个时间戳。
// 时间按实际写入顺序传入，第 30 个倒数时间戳仍在一分钟内时不能继续写入。
func (l *Limiter) Allow(key Target, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.times == nil {
		l.times = make(map[Target][]time.Time)
	}
	a := prune(l.times[key], now)
	if !hasRoom(a, now) {
		return false
	}
	l.times[key] = append(a, now)
	return true
}
func (l *Limiter) Clean(now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for key, a := range l.times {
		if a = prune(a, now); len(a) == 0 {
			delete(l.times, key)
		} else {
			l.times[key] = a
		}
	}
}
