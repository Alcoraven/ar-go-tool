// Package reliability 管理单个 Client 内的投递标记、发送额度和重试间隔。
package reliability

import (
	"sync"
	"time"
)

type Route uint8

const (
	Callback Route = 1 << iota
	Channel
)

type record struct {
	first time.Time
	sent  Route
}

type Dedup struct {
	mu   sync.Mutex
	seen map[string]record
}

// Deliver 在同一临界区传入首次接收时间、非阻塞入队并记录成功路径。补投不重置窗口。
func (d *Dedup) Deliver(id string, now time.Time, routes Route, enqueue func(Route, time.Time) bool) {
	if routes == 0 {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.seen == nil {
		d.seen = make(map[string]record)
	}
	r, ok := d.seen[id]
	if !ok || now.Sub(r.first) >= 10*time.Minute {
		r = record{first: now}
	}
	for _, path := range []Route{Callback, Channel} {
		if routes&^r.sent&path != 0 && enqueue(path, r.first) {
			r.sent |= path
		}
	}
	d.seen[id] = r
}
func (d *Dedup) Clean(now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for id, r := range d.seen {
		if now.Sub(r.first) >= 10*time.Minute {
			delete(d.seen, id)
		}
	}
}
