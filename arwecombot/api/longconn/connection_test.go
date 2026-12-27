package longconn

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestClient(t *testing.T, m *mockQW, opts ...Option) *Client {
	t.Helper()
	base := []Option{WithCredentials("bot", "test"), WithEndpoint(m.url)}
	c, err := NewClient(append(base, opts...)...)
	check(t, err)
	t.Cleanup(func() {
		c.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		check(t, c.Wait(ctx))
	})
	return c
}

func dialTest(t *testing.T, c *Client, m *mockQW) *peer {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := async(func() error { return c.Dial(ctx) })
	in := m.next(t, cmdSubscribe)
	body := decode[map[string]string](t, in.Body)
	if body["bot_id"] != "bot" || body["secret"] != "test" || c.Status() != ClientConnecting {
		t.Fatal("bad subscription")
	}
	check(t, in.ack(0, nil))
	check(t, take(t, ch))
	return in.peer
}

func TestDialRetryAndClose(t *testing.T) {
	m := mockServer(t)
	c := newTestClient(t, m)
	var events []string
	check(t, c.OnConnectFailed(func(e LifecycleEvent) { events = append(events, "failed") }))
	check(t, c.OnConnected(func(e LifecycleEvent) { events = append(events, "connected") }))
	check(t, c.OnClosed(func(e LifecycleEvent) { events = append(events, "closed") }))
	ctx := context.Background()
	ch := async(func() error { return c.Dial(ctx) })
	in := m.next(t, cmdSubscribe)
	mustIs(t, c.Dial(ctx), ErrConnecting)
	check(t, in.ack(401, nil))
	var api *APIError
	if !errors.As(take(t, ch), &api) || api.Code != 401 || c.Status() != ClientInitialized || c.Err() != nil {
		t.Fatal("failed subscription", api)
	}
	dialTest(t, c, m)
	if !c.Connected() || c.ConnectedAt().IsZero() {
		t.Fatal(c.Status())
	}
	mustIs(t, c.Dial(ctx), ErrAlreadyConnected)
	mustIs(t, c.OnClosed(func(LifecycleEvent) {}), ErrAlreadyConnected)
	c.mu.Lock()
	s := c.current
	c.mu.Unlock()
	result := async(func() outcome { return s.send(ctx, request{cmd: cmdPing, id: "ping"}) })
	check(t, m.next(t, cmdPing).ack(0, nil))
	check(t, take(t, result).err)
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); c.Close() }()
	}
	wg.Wait()
	check(t, c.Wait(ctx))
	if c.Status() != ClientClosed || c.Err() != nil || strings.Join(events, ",") != "failed,connected,closed" {
		t.Fatal(c.Status(), c.Err(), events)
	}
	mustIs(t, c.Dial(ctx), ErrClosed)
}

func TestCloseOrCancelDuringDial(t *testing.T) {
	for _, handshake := range []bool{true, false} {
		for _, closeClient := range []bool{true, false} {
			m := mockServer(t)
			started := make(chan bool, 1)
			if handshake {
				h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { started <- true; <-r.Context().Done() }))
				t.Cleanup(h.Close)
				m.url = "ws" + strings.TrimPrefix(h.URL, "http")
			}
			c := newTestClient(t, m)
			ctx, cancel := context.WithCancel(context.Background())
			ch := async(func() error { return c.Dial(ctx) })
			if handshake {
				take(t, started)
			} else {
				m.next(t, cmdSubscribe)
			}
			if closeClient {
				check(t, take(t, async(c.Close)))
				mustIs(t, take(t, ch), ErrClosed)
			} else {
				cancel()
				mustIs(t, take(t, ch), context.Canceled)
				if c.Status() != ClientInitialized {
					t.Fatal(c.Status())
				}
			}
			cancel()
		}
	}
}

func TestIndependentWait(t *testing.T) {
	c := notificationClient(t)
	release := make(chan struct{})
	check(t, c.OnClosed(func(LifecycleEvent) { <-release }))
	check(t, take(t, async(c.Close)))
	other := async(func() error { return c.Wait(context.Background()) })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	mustIs(t, c.Wait(ctx), context.Canceled)
	close(release)
	check(t, take(t, other))
	check(t, c.Wait(context.Background()))
}
