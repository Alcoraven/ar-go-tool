package longconn

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func original(id string) *TextMessage {
	return &TextMessage{MessageBase: MessageBase{MsgID: "msg", ReqID: id, ChatType: SingleChat, ChatID: "u", ReceivedAt: time.Now()}}
}

type batchResult struct {
	results []SendResult
	err     error
}

func batchCall(fn func() ([]SendResult, error)) <-chan batchResult {
	return async(func() batchResult { r, err := fn(); return batchResult{r, err} })
}

func TestBatchOrderingAndValidation(t *testing.T) {
	m := mockServer(t)
	c := newTestClient(t, m)
	ctx := context.Background()
	_, err := c.SendMarkdown(ctx, []ChatTarget{User("u")}, "a")
	mustIs(t, err, ErrNotConnected)
	dialTest(t, c, m)
	targets := []ChatTarget{User("u"), {}, Group("g"), User("u")}
	for _, bad := range []string{"", string([]byte{255}), strings.Repeat("x", 20481)} {
		_, err := c.SendMarkdown(ctx, targets, bad)
		mustIs(t, err, ErrInvalidArgument)
	}
	_, err = c.SendMarkdown(ctx, nil, "a")
	mustIs(t, err, ErrInvalidArgument)
	content := "*" + strings.Repeat("x", 20479)
	if !ValidMarkdown(content) || EscapeMarkdown("a*b") != "a\\*b" {
		t.Fatal("markdown")
	}
	ch := batchCall(func() ([]SendResult, error) { return c.SendMarkdown(ctx, targets, content) })
	var ids []string
	for i := 0; i < 3; i++ {
		in := m.next(t, cmdSend)
		b := decode[map[string]any](t, in.Body)
		if b["markdown"].(map[string]any)["content"] != content {
			t.Fatal("modified content")
		}
		ids = append(ids, in.Headers.ReqID)
		if b["chatid"] == "g" {
			check(t, in.ack(42, nil))
		} else {
			check(t, in.ack(0, nil))
		}
	}
	got := take(t, ch)
	check(t, got.err)
	for i, r := range got.results {
		if r.Target != targets[i] {
			t.Fatal(got)
		}
	}
	rs := got.results
	if len(rs) != 4 || rs[0].ReqID == rs[3].ReqID || rs[0].Err != nil || rs[3].Err != nil || len(m.recv) > 0 {
		t.Fatal(got)
	}
	mustIs(t, rs[1].Err, ErrInvalidArgument)
	var api *APIError
	if !errors.As(rs[2].Err, &api) || api.Code != 42 {
		t.Fatal(rs[2].Err)
	}
}

func TestConcurrentBatchesCanceled(t *testing.T) {
	m := mockServer(t)
	c := newTestClient(t, m)
	dialTest(t, c, m)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	targets := make([]ChatTarget, 25)
	for i := range targets {
		targets[i] = User("u")
	}
	run := func() ([]SendResult, error) { return c.SendMarkdown(ctx, targets, "body") }
	a, b := batchCall(run), batchCall(run)
	for i := 0; i < 10; i++ {
		m.next(t, cmdSend)
	}
	if len(c.slots) != 10 {
		t.Fatal(len(c.slots))
	}
	cancel()
	written := 0
	for _, ch := range []<-chan batchResult{a, b} {
		got := take(t, ch)
		check(t, got.err)
		if len(got.results) != len(targets) {
			t.Fatal(got)
		}
		for _, r := range got.results {
			if r.Target != User("u") {
				t.Fatal(r)
			}
			mustIs(t, r.Err, context.Canceled)
			if errors.Is(r.Err, ErrUnconfirmed) {
				written++
			}
		}
	}
	if written != 10 || len(m.recv) != 0 || len(c.slots) != 0 {
		t.Fatal(written)
	}
}
func TestReplyPaths(t *testing.T) {
	m := mockServer(t)
	c := newTestClient(t, m)
	ctx := context.Background()
	queue, err := c.Callbacks()
	check(t, err)
	done := make(chan SendResult, 1)
	check(t, c.OnText(func(c *Client, msg *TextMessage) error { done <- c.ReplyMarkdown(ctx, msg, "callback"); return nil }))
	p := dialTest(t, c, m)
	p.push(t, cmdMessage, "original", textBody("id"))
	msg := take(t, queue)
	other := async(func() SendResult { return c.ReplyMarkdown(ctx, msg, "channel") })
	for i := 0; i < 2; i++ {
		in := m.next(t, cmdReply)
		if in.Headers.ReqID != "original" {
			t.Fatal(in.frame)
		}
		check(t, in.ack(0, nil))
	}
	check(t, take(t, done).Err)
	check(t, take(t, other).Err)
	mustIs(t, c.ReplyMarkdown(ctx, &EnterChatEvent{}, "x").Err, ErrUnsupportedMessage)
	stale := original("stale")
	stale.ReceivedAt = stale.ReceivedAt.Add(-24 * time.Hour)
	mustIs(t, c.ReplyMarkdown(ctx, stale, "x").Err, ErrInvalidArgument)
}
