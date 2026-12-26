package longconn

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"testing"
	"time"
)

func TestSendMarkdownAndReply(t *testing.T) {
	c, p := connected(t, time.Hour)
	ctx := context.Background()
	const id = "CaseSensitive+=="
	const content = "**告警**\n详情 <1>"
	result := make(chan error, 1)
	go func() { result <- c.SendMarkdown(ctx, SingleChat, id, content) }()
	user := read(t, p, "aibot_send_msg")
	groupResult := make(chan error, 1)
	go func() { groupResult <- c.SendMarkdown(ctx, GroupChat, id, content) }()
	group := read(t, p, "aibot_send_msg")
	replyResult := make(chan error, 1)
	go func() { replyResult <- c.Reply(ctx, "inbound", content) }()
	reply := read(t, p, "aibot_respond_msg")

	if reply.Headers.ReqID != "inbound" || user.Headers.ReqID == group.Headers.ReqID ||
		user.Headers.ReqID == "inbound" || group.Headers.ReqID == "inbound" {
		t.Fatal("push reused an existing request ID or reply lost its callback ID")
	}
	for i, f := range []frame{user, group, reply} {
		var b struct {
			ID   string   `json:"chatid"`
			Kind ChatType `json:"chat_type"`
			Type string   `json:"msgtype"`
			Text struct {
				Content string `json:"content"`
			} `json:"markdown"`
		}
		if err := json.Unmarshal(f.Body, &b); err != nil || b.Type != "markdown" || b.Text.Content != content {
			t.Fatalf("bad markdown body %s", f.Body)
		}
		if i < 2 && (b.ID != id || b.Kind != ChatType(i+1)) || i == 2 && (b.ID != "" || b.Kind != 0) {
			t.Fatalf("bad target %s", f.Body)
		}
	}
	write(t, p, frame{Headers: group.Headers}) // absent errcode
	confirm(t, p, reply.Headers.ReqID, 0)
	confirm(t, p, group.Headers.ReqID, 846607)
	confirm(t, p, user.Headers.ReqID, 0)
	if err := recv(t, result); err != nil {
		t.Fatal(err)
	}
	var api *APIError
	if err := recv(t, groupResult); !errors.As(err, &api) || api.Code != 846607 || errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("wrong group result: %v", err)
	}
	if err := recv(t, replyResult); err != nil {
		t.Fatal(err)
	}
}

func TestSendMarkdownBeforeWrite(t *testing.T) {
	c, p := connected(t, time.Hour)
	maxBody := strings.Repeat("中", 6826) + "ab" // exactly 20480 bytes
	for _, tc := range []struct {
		kind        ChatType
		id, content string
	}{
		{0, "u", "x"}, {3, "u", "x"}, {SingleChat, " ", "x"}, {GroupChat, "\xff", "x"},
		{SingleChat, "u", ""}, {GroupChat, "g", "\xff"}, {SingleChat, "u", maxBody + "a"},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		err := c.SendMarkdown(ctx, tc.kind, tc.id, tc.content)
		cancel()
		if err == nil || errors.Is(err, ErrUnconfirmed) {
			t.Fatalf("invalid push was not rejected locally: %v", err)
		}
	}

	c.writeGate <- struct{}{}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	err := c.SendMarkdown(ctx, GroupChat, "queued", "not written")
	cancel()
	<-c.writeGate
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("waiting for writer: %v", err)
	}
	result := make(chan error, 1)
	go func() { result <- c.SendMarkdown(context.Background(), SingleChat, "u", maxBody) }()
	f := read(t, p, "aibot_send_msg")
	if !strings.Contains(string(f.Body), maxBody) {
		t.Fatal("invalid or expired request wrote a frame before the valid one")
	}
	confirm(t, p, f.Headers.ReqID, 0)
	if err := recv(t, result); err != nil {
		t.Fatal(err)
	}
}

func TestSendMarkdownUnconfirmed(t *testing.T) {
	c, p := connected(t, time.Hour)
	result := make(chan error, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { result <- c.SendMarkdown(ctx, GroupChat, "g", "first") }()
	first := read(t, p, "aibot_send_msg")
	cancel()
	if err := recv(t, result); !errors.Is(err, ErrUnconfirmed) || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled after write: %v", err)
	}
	go func() { result <- c.SendMarkdown(context.Background(), GroupChat, "g", "next") }()
	next := read(t, p, "aibot_send_msg")
	if next.Headers.ReqID == first.Headers.ReqID {
		t.Fatal("push reused a canceled request ID")
	}
	confirm(t, p, first.Headers.ReqID, 0) // late ACK cannot settle the next push
	c.stop(&APIError{Code: 846609})       // e.g. heartbeat rejected
	var api *APIError
	if err := recv(t, result); !errors.Is(err, ErrUnconfirmed) || errors.As(err, &api) {
		t.Fatalf("lost connection after write: %v", err)
	}
	if err := c.SendMarkdown(context.Background(), SingleChat, "u", "x"); !errors.Is(err, ErrClosed) ||
		errors.Is(err, ErrUnconfirmed) || errors.As(err, &api) {
		t.Fatalf("closed before write: %v", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.pending) != 0 {
		t.Fatal("outstanding pushes leaked")
	}
}

func TestSendMarkdownTransportWriteFailure(t *testing.T) {
	c, _ := connected(t, time.Hour)
	// Keep the reader alive but make WriteJSON fail at the transport boundary.
	if err := c.conn.NetConn().(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	err := c.SendMarkdown(context.Background(), GroupChat, "group", "content")
	if !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("transport write failed but delivery was treated as certain: %v", err)
	}
	recv(t, c.Done())
}
