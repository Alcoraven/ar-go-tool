package longconn

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// S04、S05、Q01：同一回调跨消息类型复用 ReqID，刷新和卡片更新不占会话额度。
func TestSharedReplyAndLimit(t *testing.T) {
	m := mockServer(t)
	c := newTestClient(t, m)
	dialTest(t, c, m)
	ctx := context.Background()
	msg := original("common")
	round := func(fn func() SendResult, cmd string) {
		t.Helper()
		ch := async(fn)
		in := m.next(t, cmd)
		if in.Headers.ReqID != "common" {
			t.Fatal("request mismatch")
		}
		check(t, in.ack(0, nil))
		check(t, take(t, ch).Err)
	}
	round(func() SendResult { return c.ReplyMarkdown(ctx, msg, "markdown") }, cmdReply)
	round(func() SendResult { return c.ReplyFile(ctx, msg, UploadedFile("file")) }, cmdReply)
	var streams []*Stream
	for i := 0; i < 2; i++ {
		ch := startStream(c, msg, "initial")
		in := streamFrame(t, m, "", "initial", false)
		if in.Headers.ReqID != msg.ReqID {
			t.Fatal("wrong reply id")
		}
		check(t, in.ack(0, nil))
		got := take(t, ch)
		check(t, got.r.Err)
		streams = append(streams, got.s)
	}
	if streams[0].ID() == streams[1].ID() {
		t.Fatal("same stream id")
	}
	targets := make([]ChatTarget, 26)
	for i := range targets {
		targets[i] = User("u")
	}
	ch := batchCall(func() ([]SendResult, error) { return c.SendMarkdown(ctx, targets, "quota") })
	for range targets {
		check(t, m.next(t, cmdSend).ack(0, nil))
	}
	got := take(t, ch)
	check(t, got.err)
	for _, r := range got.results {
		check(t, r.Err)
	}
	mustIs(t, c.ReplyMarkdown(ctx, msg, "over").Err, ErrRateLimited)
	for _, s := range streams {
		round(func() SendResult { return s.Append(ctx, " update", false) }, cmdReply)
		round(func() SendResult { return s.Finish(ctx) }, cmdReply)
	}
	e := &TemplateCardEvent{MessageBase: msg.MessageBase, TaskID: "task"}
	round(func() SendResult { return c.UpdateTemplateCard(ctx, e, exampleCard()) }, cmdUpdate)
	if len(m.recv) > 0 {
		t.Fatal("extra frame")
	}
}

// C02、R03、Q01：断线前后使用同一 Client 的回调、通道、去重和限流状态。
func TestReconnectPreservesDeliveryAndQuota(t *testing.T) {
	m := mockServer(t)
	c := newTestClient(t, m, WithReconnectInterval(time.Millisecond, time.Millisecond), WithChannelBufferSize(1), WithMaxSendRetries(0))
	q, err := c.Callbacks()
	check(t, err)
	done := make(chan string, 8)
	check(t, c.OnText(func(_ *Client, b *TextMessage) error { done <- b.MsgID; return nil }))
	p := dialTest(t, c, m)
	p.push(t, cmdMessage, "first", textBody("first"))
	if take(t, done) != "first" {
		t.Fatal("missing callback")
	}
	p.push(t, cmdMessage, "second", textBody("second"))
	if take(t, done) != "second" {
		t.Fatal("missing callback")
	}
	fence(t, c, m)
	if c.Dropped().Channel != 1 || take(t, q).Base().MsgID != "first" {
		t.Fatal(c.Dropped())
	}
	ctx := context.Background()
	targets := make([]ChatTarget, 30)
	for i := range targets {
		targets[i] = User("u")
	}
	ch := batchCall(func() ([]SendResult, error) { return c.SendMarkdown(ctx, targets, "before") })
	for range targets {
		check(t, m.next(t, cmdSend).ack(0, nil))
	}
	check(t, take(t, ch).err)
	p.Close()
	next := m.next(t, cmdSubscribe)
	waiting := batchCall(func() ([]SendResult, error) { return c.SendMarkdown(ctx, []ChatTarget{User("u"), Group("u")}, "after") })
	check(t, next.ack(0, nil))
	in := m.next(t, cmdSend)
	if decode[map[string]any](t, in.Body)["chat_type"] != float64(GroupChat) {
		t.Fatal("quota lost")
	}
	check(t, in.ack(0, nil))
	got := take(t, waiting)
	check(t, got.err)
	mustIs(t, got.results[0].Err, ErrRateLimited)
	check(t, got.results[1].Err)
	for _, id := range []string{"first", "second"} {
		next.push(t, cmdMessage, id, textBody(id))
	}
	if take(t, q).Base().MsgID != "second" {
		t.Fatal("duplicate channel delivery")
	}
	fence(t, c, m)
	c.Close()
	check(t, c.Wait(ctx))
	if len(done) != 0 || len(q) != 0 || c.Dropped().Channel != 1 {
		t.Fatal("duplicate or lost stats")
	}
}

// R01、F02：直接文件被忽略。收到引用后由调用方决定是否下载，可在关闭 Client 后执行。
func TestQuotedFileToDownload(t *testing.T) {
	plain := []byte("authorized report")
	data, key := fixture(plain)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.Write(data) }))
	defer srv.Close()
	m := mockServer(t)
	c := newTestClient(t, m)
	q, err := c.Callbacks()
	check(t, err)
	check(t, c.OnText(func(_ *Client, b *TextMessage) error { b.Quote.File.URL = "changed"; b.RawJSON[0] = 0; return nil }))
	p := dialTest(t, c, m)
	file := map[string]string{"url": srv.URL, "aeskey": key}
	p.push(t, cmdMessage, "direct", map[string]any{"msgtype": "file", "file": file})
	b := textBody("quoted")
	b["quote"] = map[string]any{"msgtype": "file", "file": file}
	p.push(t, cmdMessage, "request", b)
	msg := take(t, q).(*TextMessage)
	c.Close()
	check(t, c.Wait(context.Background()))
	if calls.Load() != 0 || msg.Content != "run" || msg.Quote.File.URL != srv.URL || !bytes.Contains(msg.RawJSON, []byte("request")) {
		t.Fatal("unexpected side effect")
	}
	path := filepath.Join(t.TempDir(), "out")
	check(t, DownloadFile(context.Background(), msg.Quote.File.URL, msg.Quote.File.AESKey, path))
	got, err := os.ReadFile(path)
	check(t, err)
	if calls.Load() != 1 || !bytes.Equal(got, plain) {
		t.Fatal("wrong download")
	}
}

// C03、Q02：关闭释放已写请求，未读的外部缓冲不影响回调中的 Close 与外部 Wait。
func TestCloseInsideHandler(t *testing.T) {
	m := mockServer(t)
	c := newTestClient(t, m, WithCallbackConcurrency(1))
	queue, err := c.Callbacks()
	check(t, err)
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	var handled atomic.Int32
	check(t, c.OnText(func(c *Client, msg *TextMessage) error {
		<-release
		handled.Add(1)
		return c.Close()
	}))
	p := dialTest(t, c, m)
	for _, id := range []string{"x", "y", "z"} {
		p.push(t, cmdMessage, id, textBody(id))
	}
	fence(t, c, m)
	send := async(func() SendResult { return c.ReplyMarkdown(context.Background(), original("busy"), "waiting") })
	m.next(t, cmdReply)
	close(release)
	mustIs(t, take(t, send).Err, ErrClosed, ErrUnconfirmed)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	check(t, c.Wait(ctx))
	if handled.Load() != 3 || len(queue) != 3 || c.Status() != ClientClosed {
		t.Fatal(handled.Load(), len(queue), c.Status())
	}
}

func TestMixedBatchSlots(t *testing.T) {
	m := mockServer(t)
	c := newTestClient(t, m)
	dialTest(t, c, m)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	targets := make([]ChatTarget, 8)
	for i := range targets {
		targets[i] = Group("g")
	}
	a := batchCall(func() ([]SendResult, error) { return c.SendFile(ctx, targets[:4], UploadedFile("media")) })
	b := batchCall(func() ([]SendResult, error) { return c.SendTemplateCard(ctx, targets[:4], exampleCard()) })
	d := batchCall(func() ([]SendResult, error) { return c.SendMarkdown(ctx, targets, "t") })
	seen := make(map[string]bool)
	for i := 0; i < 10; i++ {
		in := m.next(t, cmdSend)
		seen[decode[map[string]any](t, in.Body)["msgtype"].(string)] = true
	}
	if len(c.slots) != 10 || len(seen) < 2 {
		t.Fatal(len(c.slots), seen)
	}
	cancel()
	written := 0
	for _, ch := range []<-chan batchResult{a, b, d} {
		result := take(t, ch)
		check(t, result.err)
		for _, r := range result.results {
			mustIs(t, r.Err, context.Canceled)
			if errors.Is(r.Err, ErrUnconfirmed) {
				written++
			}
		}
	}
	if written != 10 || len(c.slots) > 0 {
		t.Fatal("wrong slots", written)
	}
}
