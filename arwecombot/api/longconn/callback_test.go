package longconn

import (
	"context"
	"errors"
	"testing"
	"time"
)

func (p *peer) push(t *testing.T, cmd, id string, body any) {
	t.Helper()
	check(t, p.send(map[string]any{"cmd": cmd, "headers": headers{id}, "body": body}))
}

func TestCallbackIsolationAndDrain(t *testing.T) {
	m := mockServer(t)
	c := newTestClient(t, m)
	queue, err := c.Callbacks()
	check(t, err)
	notifications := make(chan ErrorEvent, 4)
	check(t, c.OnError(func(_ *Client, e *ErrorEvent) { notifications <- *e }))
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	done := make(chan *TemplateCardEvent, 1)
	check(t, c.OnTemplateCard(func(_ *Client, e *TemplateCardEvent) error {
		e.RawJSON[0] = 0
		e.SelectedItems[0].OptionIDs[0] = "changed"
		e.MsgID = ""
		return errors.New("business error")
	}))
	check(t, c.OnTemplateCard(func(_ *Client, e *TemplateCardEvent) error { panic("test") }))
	check(t, c.OnTemplateCard(func(_ *Client, e *TemplateCardEvent) error { done <- e; <-release; return errors.New("late error") }))
	p := dialTest(t, c, m)
	q2, err := c.Callbacks()
	check(t, err)
	if q2 != queue {
		t.Fatal("channel changed")
	}
	mustIs(t, c.OnText(nil), ErrAlreadyConnected)
	p.push(t, cmdEvent, "r", cardEvent("card", CardVoteInteraction))
	e := take(t, done)
	other := take(t, queue).(*TemplateCardEvent)
	for _, msg := range []*TemplateCardEvent{e, other} {
		if msg.RawJSON[0] != '{' || msg.SelectedItems[0].OptionIDs[0] != "x" || msg.MsgID != "card" {
			t.Fatal("not isolated")
		}
	}
	if take(t, notifications).Type != ErrorCallback || take(t, notifications).Type != ErrorPanic {
		t.Fatal("missing error")
	}
	check(t, take(t, async(c.Close)))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	mustIs(t, c.Wait(ctx), context.DeadlineExceeded)
	close(release)
	check(t, c.Wait(context.Background()))
	if take(t, notifications).Err.Error() != "late error" {
		t.Fatal("lost final error")
	}
	if _, ok := <-queue; ok {
		t.Fatal("channel not closed")
	}
}

func TestIndependentRedelivery(t *testing.T) {
	m := mockServer(t)
	c := newTestClient(t, m, WithChannelBufferSize(1), WithCallbackQueueSize(1), WithCallbackConcurrency(1))
	q, err := c.Callbacks()
	check(t, err)
	notices := make(chan ErrorType, 6)
	check(t, c.OnError(func(_ *Client, e *ErrorEvent) { notices <- e.Type }))
	handled := make(chan string, 8)
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	check(t, c.OnText(func(_ *Client, b *TextMessage) error {
		handled <- b.MsgID
		if b.MsgID == "a" {
			<-release
		}
		return nil
	}))
	p := dialTest(t, c, m)
	push := func(id string) { p.push(t, cmdMessage, id, textBody(id)) }
	push("a")
	if take(t, handled) != "a" {
		t.Fatal("a")
	}
	push("b")
	if take(t, notices) != ErrorChannelFull || take(t, q).Base().MsgID != "a" {
		t.Fatal("channel not full")
	}
	push("b")
	if take(t, q).Base().MsgID != "b" {
		t.Fatal("b not redelivered")
	}
	push("c")
	if take(t, notices) != ErrorCallbackQueueFull || take(t, q).Base().MsgID != "c" {
		t.Fatal("queue not full")
	}
	close(release)
	if take(t, handled) != "b" {
		t.Fatal("queued b")
	}
	push("c")
	if take(t, handled) != "c" || len(q) != 0 || c.Dropped() != (DropStats{Channel: 1, Callback: 1}) {
		t.Fatal("duplicate", c.Dropped())
	}
}

func TestReceiveFilters(t *testing.T) {
	m := mockServer(t)
	c := newTestClient(t, m)
	events := make(chan ErrorEvent, 2)
	check(t, c.OnError(func(_ *Client, e *ErrorEvent) { events <- *e }))
	received := make(chan string, 2)
	check(t, c.OnEnterChat(func(_ *Client, e *EnterChatEvent) error { received <- e.MsgID; return nil }))
	p := dialTest(t, c, m)
	_, err := c.Callbacks()
	mustIs(t, err, ErrAlreadyConnected)
	for _, kind := range []string{"file", "text", "image", "unknown"} {
		p.push(t, cmdMessage, "r", map[string]string{"msgtype": kind})
	}
	for _, kind := range []string{"feedback_event", "enter_chat"} {
		p.push(t, cmdEvent, "r", map[string]any{"event": map[string]string{"eventtype": kind}})
	}
	p.push(t, cmdEvent, "r", map[string]any{"msgid": "enter", "event": map[string]string{"eventtype": "enter_chat"}})
	if take(t, received) != "enter" {
		t.Fatal("enter")
	}
	c.Close()
	check(t, c.Wait(context.Background()))
	if len(events) != 1 || take(t, events).Type != ErrorParse || len(m.recv) > 0 {
		t.Fatal("unexpected notifications")
	}
}

func TestMalformedCallbackHeaders(t *testing.T) {
	m := mockServer(t)
	c := newTestClient(t, m)
	var notices []ErrorEvent
	check(t, c.OnError(func(_ *Client, e *ErrorEvent) { notices = append(notices, *e) }))
	received := make(chan string, 8)
	check(t, c.OnText(func(_ *Client, b *TextMessage) error { received <- b.MsgID; return nil }))
	p := dialTest(t, c, m)
	bad := func(cmd string, head any, body any) {
		check(t, p.send(map[string]any{"cmd": cmd, "headers": head, "body": body}))
	}
	invalid := map[string]any{"req_id": 123}
	bad(cmdMessage, invalid, textBody("numeric"))
	bad(cmdMessage, map[string]any{"req_id": nil}, textBody("null"))
	bad(cmdMessage, []int{1}, textBody("array"))
	other := textBody("foreign")
	other["aibotid"] = "another"
	bad(cmdMessage, invalid, other)
	bad(cmdMessage, invalid, map[string]string{"msgid": "direct", "msgtype": "file"})
	bad(cmdEvent, invalid, map[string]any{"msgid": "unsubscribed", "event": map[string]string{"eventtype": "enter_chat"}})
	bad("unknown", invalid, textBody("ignore"))
	// 无效应答不能占用业务路由，也不能抢走相同请求号的正常 ACK。
	reply := async(func() SendResult { return c.ReplyMarkdown(context.Background(), original("ack"), "reply") })
	in := m.next(t, cmdReply)
	check(t, p.send(map[string]any{"headers": in.Headers, "errcode": "broken", "body": textBody("ack")}))
	check(t, in.ack(0, nil))
	check(t, take(t, reply).Err)
	// 错误消息不占去重记录，同一 MsgID 的修正推送仍应投递。
	p.push(t, cmdMessage, "ok", textBody("numeric"))
	fence(t, c, m)
	check(t, c.Close())
	check(t, c.Wait(context.Background()))
	if len(received) != 1 || take(t, received) != "numeric" || len(notices) != 3 {
		t.Fatal("bad callback or notice count", len(received), notices)
	}
	for i, id := range []string{"numeric", "null", "array"} {
		n := notices[i]
		if n.Type != ErrorParse || n.MsgID != id || n.ReqID != "" || n.Err == nil {
			t.Fatalf("bad notice %+v", n)
		}
	}
}
