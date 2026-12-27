package longconn

import (
	"testing"
	"time"
)

func notificationClient(t *testing.T) *Client {
	t.Helper()
	c, err := NewClient(WithCredentials("bot", "test"))
	check(t, err)
	return c
}
func finishNotifications(t *testing.T, c *Client) {
	t.Helper()
	c.mu.Lock()
	c.status = ClientClosed
	c.notifyLocked(onClosed, LifecycleEvent{})
	c.mu.Unlock()
	select {
	case <-c.drained:
	case <-time.After(3 * time.Second):
		t.Fatal("drain stuck")
	}
}
func TestLifecycleIsolation(t *testing.T) {
	c := notificationClient(t)
	mustIs(t, c.OnConnected(nil), ErrInvalidArgument)
	mustIs(t, c.OnError(nil), ErrInvalidArgument)
	var order []int
	events := make(chan ErrorEvent, 2)
	check(t, c.OnConnected(func(LifecycleEvent) { order = append(order, 1); panic(nil) }))
	check(t, c.OnConnected(func(LifecycleEvent) { order = append(order, 2) }))
	check(t, c.OnClosed(func(LifecycleEvent) { order = append(order, 3) }))
	check(t, c.OnError(func(_ *Client, e *ErrorEvent) { e.Stack[0] = 0; e.Err = nil; panic("nested") }))
	check(t, c.OnError(func(_ *Client, e *ErrorEvent) { events <- *e }))
	c.mu.Lock()
	c.startNotificationsLocked()
	c.notifyLocked(onConnected, LifecycleEvent{})
	c.mu.Unlock()
	finishNotifications(t, c)
	if len(order) != 3 || order[0] != 1 || order[1] != 2 || order[2] != 3 {
		t.Fatal(order)
	}
	if len(events) != 1 {
		t.Fatal(len(events))
	}
	if e := <-events; e.Type != ErrorPanic || e.Stack[0] == 0 || e.Err == nil || e.Time.IsZero() {
		t.Fatal(e)
	}
}

func TestErrorQueueOverflow(t *testing.T) {
	c := notificationClient(t)
	started := make(chan bool, 1)
	release := make(chan struct{})
	count := 0
	check(t, c.OnError(func(_ *Client, e *ErrorEvent) {
		count++
		if count == 1 {
			started <- true
			<-release
		}
	}))
	c.mu.Lock()
	c.startNotificationsLocked()
	c.mu.Unlock()
	c.report(ErrorEvent{})
	take(t, started)
	for i := 0; i < 65; i++ {
		c.report(ErrorEvent{})
	}
	if got := c.Dropped(); got != (DropStats{ErrorEvent: 1}) {
		t.Error(got)
	}
	close(release)
	finishNotifications(t, c)
	if count != 65 {
		t.Fatal(count)
	}
	c = notificationClient(t)
	c.mu.Lock()
	c.startNotificationsLocked()
	c.mu.Unlock()
	for i := 0; i < 100; i++ {
		c.report(ErrorEvent{})
	}
	finishNotifications(t, c)
	if c.Dropped() != (DropStats{}) {
		t.Error(c.Dropped())
	}
}
