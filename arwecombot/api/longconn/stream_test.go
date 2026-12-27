package longconn

import (
	"context"
	"errors"
	"testing"
	"time"
)

type streamResult struct {
	s *Stream
	r SendResult
}

func startStream(c *Client, msg Message, content string) <-chan streamResult {
	return async(func() streamResult {
		s, r := c.ReplyStream(context.Background(), msg, content)
		return streamResult{s, r}
	})
}
func streamFrame(t *testing.T, m *mockQW, id, content string, finish bool) incoming {
	t.Helper()
	in := m.next(t, cmdReply)
	body := decode[map[string]any](t, in.Body)
	stream := body["stream"].(map[string]any)
	if stream["content"] != content || stream["finish"] != finish || stream["id"] == "" || id != "" && stream["id"] != id {
		t.Fatal(stream)
	}
	return in
}

// 用单独请求确认 reader 已经处理前一帧，避免靠睡眠判断迟到 ACK 生效。
func fence(t *testing.T, c *Client, m *mockQW) {
	t.Helper()
	ch := async(func() outcome { return c.dispatch(context.Background(), request{cmd: cmdPing, id: newID()}, false) })
	check(t, m.next(t, cmdPing).ack(0, nil))
	check(t, take(t, ch).err)
}

func TestStreamCommit(t *testing.T) {
	m := mockServer(t)
	c := newTestClient(t, m, WithACKTimeout(200*time.Millisecond))
	dialTest(t, c, m)
	ctx := context.Background()
	msg := original("r")
	first := startStream(c, msg, "ABC")
	check(t, streamFrame(t, m, "", "ABC", false).ack(0, nil))
	got := take(t, first)
	check(t, got.r.Err)
	s := got.s
	if s.CreatedAt().IsZero() || s.Content() != "ABC" || s.Status() != StreamActive {
		t.Fatal("first")
	}
	ch := async(func() SendResult { return s.Append(ctx, "D", false) })
	in := streamFrame(t, m, s.ID(), "ABCD", false)
	if s.Content() != "ABC" || s.Status() != StreamActive {
		t.Fatal("uncommitted")
	}
	check(t, in.ack(400, nil))
	if take(t, ch).Err == nil || s.Content() != "ABC" {
		t.Fatal("rejection overwrote content")
	}
	ch = async(func() SendResult { return s.Append(ctx, "E", false) })
	late := streamFrame(t, m, s.ID(), "ABCE", false)
	r := take(t, ch)
	mustIs(t, r.Err, ErrACKTimeout, ErrUnconfirmed)
	if s.Status() != StreamPending || s.Content() != "ABC" {
		t.Fatal("timeout")
	}
	mustIs(t, c.ReplyMarkdown(ctx, msg, "x").Err, ErrRequestPending)
	mustIs(t, s.Finish(ctx).Err, ErrRequestPending)
	check(t, late.ack(0, nil))
	fence(t, c, m)
	if s.Status() != StreamActive || s.Content() != "ABCE" {
		t.Fatal("late ACK lost")
	}
	mustIs(t, r.Err, ErrACKTimeout)
	ch = async(func() SendResult { return s.Finish(ctx) })
	late = streamFrame(t, m, s.ID(), "ABCE", true)
	mustIs(t, take(t, ch).Err, ErrUnconfirmed)
	check(t, late.ack(0, nil))
	fence(t, c, m)
	if s.Status() != StreamFinished {
		t.Fatal(s.Status())
	}
	mustIs(t, s.Update(ctx, "fail", true).Err, ErrStreamFinished)
}

func TestStreamFirstFailure(t *testing.T) {
	m := mockServer(t)
	c := newTestClient(t, m, WithACKTimeout(200*time.Millisecond))
	dialTest(t, c, m)
	msg := original("r")
	first := startStream(c, msg, "x")
	check(t, streamFrame(t, m, "", "x", false).ack(403, nil))
	if got := take(t, first); got.s != nil || got.r.Err == nil {
		t.Fatal(got)
	}
	first = startStream(c, msg, "x")
	late := streamFrame(t, m, "", "x", false)
	got := take(t, first)
	mustIs(t, got.r.Err, ErrACKTimeout)
	if got.s == nil || got.s.Status() != StreamPending {
		t.Fatal(got)
	}
	check(t, late.ack(403, nil))
	fence(t, c, m)
	if got.s.Status() != StreamInvalid {
		t.Fatal("late refusal")
	}
}
func TestStreamRecovery(t *testing.T) {
	for _, confirmed := range []bool{false, true} {
		m := mockServer(t)
		c := newTestClient(t, m, WithReconnectInterval(time.Millisecond, time.Millisecond))
		dialTest(t, c, m)
		ctx := context.Background()
		first := startStream(c, original("r"), "base")
		in := streamFrame(t, m, "", "base", false)
		var s *Stream
		if confirmed {
			check(t, in.ack(0, nil))
			s = take(t, first).s
			ch := async(func() SendResult { return s.Append(ctx, "!", true) })
			streamFrame(t, m, s.ID(), "base!", true).Close()
			mustIs(t, take(t, ch).Err, ErrUnconfirmed)
		} else {
			in.Close()
			got := take(t, first)
			mustIs(t, got.r.Err, ErrUnconfirmed)
			s = got.s
		}
		check(t, m.next(t, cmdSubscribe).ack(0, nil))
		if !confirmed {
			mustIs(t, s.Append(ctx, "x", false).Err, ErrInvalidArgument)
			mustIs(t, s.Finish(ctx).Err, ErrInvalidArgument)
		}
		ch := async(func() SendResult {
			if confirmed {
				return s.Append(ctx, "x", false)
			}
			return s.Update(ctx, "basex", false)
		})
		in = streamFrame(t, m, s.ID(), "basex", false)
		if in.Headers.ReqID != "r" {
			t.Fatal(in)
		}
		check(t, in.ack(0, nil))
		check(t, take(t, ch).Err)
		ch = async(func() SendResult { return s.Finish(ctx) })
		check(t, streamFrame(t, m, s.ID(), "basex", true).ack(846605, nil))
		var api *APIError
		if !errors.As(take(t, ch).Err, &api) || s.Status() != StreamInvalid {
			t.Fatal(s.Status())
		}
		mustIs(t, s.Finish(ctx).Err, ErrStreamInvalid)
		c.Close()
	}
}
func TestStreamExpired(t *testing.T) {
	c := notificationClient(t)
	defer c.Close()
	s := &Stream{client: c, created: time.Now().Add(-streamLife), op: make(chan struct{}, 1), status: StreamPending}
	if s.Status() != StreamExpired {
		t.Fatal("expiry")
	}
	s.resolve(outcome{}, "late", false, false)
	mustIs(t, s.Finish(context.Background()).Err, ErrStreamExpired)
	if s.Status() != StreamExpired || s.Content() != "late" {
		t.Fatal("late ACK reopened expired stream")
	}
}

// BUG-004：被另一个操作占用时，有效期仍约束排队者，不能约束已在途的 ACK。
func TestStreamExpiryWhileBlocked(t *testing.T) {
	c := notificationClient(t)
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	s := &Stream{client: c, op: make(chan struct{}, 1), created: time.Now().Add(-streamLife + 50*time.Millisecond), confirmed: true, content: "V1"}
	s.op <- struct{}{}
	mustIs(t, s.Finish(ctx).Err, ErrStreamExpired)
	mustIs(t, s.Append(ctx, "x", false).Err, ErrStreamExpired)
	if s.Status() != StreamExpired || s.Content() != "V1" || ctx.Err() != nil {
		t.Fatal("expired operation did not stop")
	}
	<-s.op
}

func TestStreamAcknowledgedAfterExpiry(t *testing.T) {
	for _, late := range []bool{false, true} {
		for _, finish := range []bool{false, true} {
			m := mockServer(t)
			c := newTestClient(t, m, WithACKTimeout(2*time.Second))
			dialTest(t, c, m)
			first := startStream(c, original("expiry"), "V1")
			check(t, streamFrame(t, m, "", "V1", false).ack(0, nil))
			got := take(t, first)
			check(t, got.r.Err)
			s := got.s
			s.created = time.Now().Add(-streamLife + 150*time.Millisecond)
			ctx, cancel := context.WithCancel(context.Background())
			ch := async(func() SendResult { return s.Update(ctx, "V2", finish) })
			in := streamFrame(t, m, s.ID(), "V2", finish)
			var before SendResult
			if late {
				cancel()
				before = take(t, ch)
				mustIs(t, before.Err, ErrUnconfirmed, context.Canceled)
			}
			<-time.After(time.Until(s.CreatedAt().Add(streamLife)))
			if s.Status() != StreamExpired {
				t.Fatal("expected expiry before ACK")
			}
			check(t, in.ack(0, nil))
			if late {
				fence(t, c, m)
				mustIs(t, before.Err, ErrUnconfirmed, context.Canceled)
			} else {
				check(t, take(t, ch).Err)
			}
			cancel()
			want, blocked := StreamExpired, ErrStreamExpired
			if finish {
				want, blocked = StreamFinished, ErrStreamFinished
			}
			if s.Content() != "V2" || s.Status() != want {
				t.Fatalf("late=%v finish=%v got=%v", late, finish, s.Status())
			}
			mustIs(t, s.Finish(context.Background()).Err, blocked)
			check(t, c.Close())
		}
	}
}

func TestInvalidStreamCodes(t *testing.T) {
	for _, code := range []int{846604, 846605, 846608, 846607, 40006} {
		s := &Stream{created: time.Now(), confirmed: true, content: "base"}
		s.resolve(outcome{err: &APIError{Code: code}}, "proposed", true, false)
		if (s.Status() == StreamInvalid) != (code != 846607 && code != 40006) || s.Content() != "base" {
			t.Fatal(code, s.Status())
		}
	}
}
