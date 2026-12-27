package longconn

import (
	"context"
	"errors"
	"testing"
	"time"
)

type fakeSocket struct {
	socket
	before func() error
	write  func(frame) error
	t      *testing.T
}

func (w *fakeSocket) SetWriteDeadline(time.Time) error {
	if w.before != nil {
		return w.before()
	}
	return nil
}
func (w *fakeSocket) WriteMessage(_ int, b []byte) error { return w.write(decode[frame](w.t, b)) }
func (w *fakeSocket) Close() error                       { return nil }
func replyACK(s *session, id string, code int) {
	s.accept(frame{Headers: headers{id}, ErrCode: &code, ErrMsg: "rejected"})
}
func mustIs(t *testing.T, err error, targets ...error) {
	t.Helper()
	for _, target := range targets {
		if !errors.Is(err, target) {
			t.Fatalf("got %v want %v", err, target)
		}
	}
}

func TestRequestMatching(t *testing.T) {
	writes := make(chan string, 10)
	w := &fakeSocket{t: t, write: func(f frame) error { writes <- f.Headers.ReqID; return nil }}
	s := newSession(1, w, defaults())
	defer s.stop(ErrClosed)
	ctx := context.Background()
	send := func(id string) <-chan outcome {
		return async(func() outcome { return s.send(ctx, request{id: id, reusable: true}) })
	}
	a := send("A")
	if take(t, writes) != "A" {
		t.Fatal("bad ID")
	}
	again := send("A")
	b := send("B")
	if take(t, writes) != "B" {
		t.Fatal("duplicate wrote before ACK")
	}
	replyACK(s, "B", 7)
	var api *APIError
	if !errors.As(take(t, b).err, &api) || api.Code != 7 || api.Msg != "rejected" {
		t.Fatal(api)
	}
	replyACK(s, "A", 0)
	check(t, take(t, a).err)
	if take(t, writes) != "A" {
		t.Fatal("reuse failed")
	}
	replyACK(s, "A", 0)
	s.stop(ErrClosed)
	check(t, take(t, again).err)
	if len(s.pending) != 0 {
		t.Fatal("pending not empty")
	}
}

func TestRequestUnconfirmed(t *testing.T) {
	for _, code := range []int{0, 400} {
		writes := make(chan struct{}, 1)
		w := &fakeSocket{t: t, write: func(f frame) error { writes <- struct{}{}; return nil }}
		s := newSession(1, w, defaults())
		seen := make(chan outcome, 2)
		r := request{id: "r", reusable: true, ackTimeout: 10 * time.Millisecond, observe: func(o outcome) { seen <- o }}
		ctx := context.Background()
		got := s.send(ctx, r)
		take(t, writes)
		mustIs(t, got.err, ErrACKTimeout, ErrUnconfirmed)
		if !take(t, seen).pending {
			t.Fatal("no pending")
		}
		mustIs(t, s.send(ctx, r).err, ErrRequestPending)
		replyACK(s, "r", code)
		o := take(t, seen)
		if (o.err == nil) != (code == 0) || o.pending || s.isPending("r") || len(writes) != 0 {
			t.Fatal(o)
		}
		mustIs(t, got.err, ErrACKTimeout, ErrUnconfirmed)
		r.ackTimeout = time.Second
		op, cancel := context.WithCancel(ctx)
		ch := async(func() outcome { return s.send(op, r) })
		take(t, writes)
		cancel()
		mustIs(t, take(t, ch).err, ErrUnconfirmed, context.Canceled)
		mustIs(t, s.send(ctx, r).err, ErrRequestPending)
		s.stop(ErrClosed)
		if len(s.pending) != 0 {
			t.Fatal("leak")
		}
	}
}

func TestWriteBoundaries(t *testing.T) {
	ctx := context.Background()
	r := request{id: "fast", ackTimeout: time.Millisecond}
	w := &fakeSocket{t: t}
	s := newSession(1, w, defaults())
	w.write = func(f frame) error { replyACK(s, "fast", 0); s.stop(errDisconnected); return errDisconnected }
	check(t, s.send(ctx, r).err)
	for _, before := range []bool{true, false} {
		w = &fakeSocket{t: t, write: func(frame) error { return errDisconnected }}
		if before {
			w.before = func() error { return errDisconnected }
		}
		s = newSession(2, w, defaults())
		err := s.send(ctx, r).err
		mustIs(t, err, errDisconnected)
		if errors.Is(err, ErrUnconfirmed) == before {
			t.Fatal(err)
		}
	}
	w = &fakeSocket{t: t}
	s = newSession(3, w, defaults())
	defer s.stop(ErrClosed)
	op, cancel := context.WithCancel(ctx)
	w.before = func() error { cancel(); return nil }
	mustIs(t, s.send(op, r).err, context.Canceled)
	if len(s.pending) > 0 {
		t.Fatal("reservation leak")
	}
}

func TestWriteAndACKHaveSeparateDeadlines(t *testing.T) {
	started, release := make(chan struct{}, 1), make(chan struct{})
	w := &fakeSocket{t: t, write: func(frame) error { started <- struct{}{}; <-release; return nil }}
	s := newSession(1, w, defaults())
	defer s.stop(ErrClosed)
	ch := async(func() outcome {
		return s.send(context.Background(), request{id: "x", ackTimeout: 100 * time.Millisecond})
	})
	take(t, started)
	<-time.After(120 * time.Millisecond)
	close(release)
	s.write <- struct{}{}
	replyACK(s, "x", 0)
	<-s.write
	check(t, take(t, ch).err)
}
