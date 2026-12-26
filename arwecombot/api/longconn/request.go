package longconn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

var counter atomic.Uint64

// ErrUnconfirmed means the write started but no matching ACK is available.
// An automatic retry could deliver the same message twice.
var ErrUnconfirmed = errors.New("wecombot: delivery unconfirmed")

// ErrACKTimeout marks a request whose original connection was still live
// when its ACK deadline elapsed. A later disconnect cannot reclassify it.
var ErrACKTimeout = errors.New("wecombot: ACK timeout")

type writeGuardKey struct{}

// WithWriteGuard runs a short check after acquiring the socket writer.
// It can reject a stale push without shortening the subsequent ACK wait.
func WithWriteGuard(ctx context.Context, check func() error) context.Context {
	return WithWritePermit(ctx, func() (func(), error) { return nil, check() })
}

// WithWritePermit acquires a permit just before writing and releases it
// when the frame write ends, before waiting for the ACK.
func WithWritePermit(ctx context.Context, acquire func() (func(), error)) context.Context {
	return context.WithValue(ctx, writeGuardKey{}, acquire)
}

type ChatType uint32

const (
	SingleChat ChatType = 1
	GroupChat  ChatType = 2
)

func newID() string {
	return "pts_" + strconv.FormatInt(time.Now().UnixNano(), 36) + "_" + strconv.FormatUint(counter.Add(1), 36)
}

// IDs are opaque. In particular, never trim or case-fold the ID sent to WeCom.
func ValidChatID(id string) bool {
	return strings.TrimSpace(id) != "" && utf8.ValidString(id) && !strings.ContainsRune(id, utf8.RuneError)
}

func invalidSubscription(code int) bool { return code == 846601 || code == 853000 || code == 846609 }

type ackResult struct {
	Code int
	Body json.RawMessage
}

func (c *Client) request(ctx context.Context, cmd, id string, body any) error {
	_, err := c.requestWithBody(ctx, cmd, id, body)
	return err
}

func (c *Client) requestWithBody(ctx context.Context, cmd, id string, body any) (json.RawMessage, error) {
	stepDeadline := time.Now().Add(ackTimeout)
	ctx, cancel := context.WithDeadline(ctx, stepDeadline)
	defer cancel()
	f := frame{Cmd: cmd, Headers: headers{ReqID: id}}
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		f.Body = data
	}
	ack := make(chan ackResult, 1)
	c.mu.Lock()
	if c.retiring.Load() {
		c.mu.Unlock()
		return nil, c.closedError()
	}
	_, used := c.replies[id]
	if _, exists := c.pending[id]; exists || used || slices.Contains(c.timedOut[:], id) {
		c.mu.Unlock()
		return nil, errors.New("wecombot: duplicate request ID")
	}
	if strings.HasPrefix(cmd, "aibot_respond_") {
		now := time.Now()
		if !now.Before(c.nextPrune) {
			for key, expires := range c.replies {
				if !now.Before(expires) {
					delete(c.replies, key)
				}
			}
			c.nextPrune = now.Add(time.Hour)
		}
		c.replies[id] = now.Add(24 * time.Hour)
	}
	c.pending[id] = ack
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		drained := c.retiring.Load() && len(c.pending) == 0
		c.mu.Unlock()
		if drained {
			c.stop(&APIError{Code: 846609})
		}
	}()
	if err := c.startWrite(ctx, f, stepDeadline); err != nil {
		if !errors.Is(err, ErrUnconfirmed) {
			c.mu.Lock()
			delete(c.replies, id)
			c.mu.Unlock()
		}
		return nil, err
	}
	var result ackResult
	var interrupted error
	select {
	case result = <-ack:
	case <-ctx.Done():
		interrupted = ctx.Err()
	case <-c.ctx.Done():
		interrupted = c.closedError()
	}
	if interrupted != nil {
		c.mu.Lock()
		disconnected := c.ctx.Err() != nil
		if !disconnected && c.pending[id] != nil && errors.Is(interrupted, context.DeadlineExceeded) {
			c.timedOut[c.nextTimeout] = id
			c.nextTimeout = (c.nextTimeout + 1) % len(c.timedOut)
		}
		c.pending[id] = nil // retain the reservation until the deferred cleanup
		c.mu.Unlock()
		// Prefer an ACK already received, including rejection immediately
		// followed by EOF. A later ACK cannot be attributed to a new send.
		select {
		case result = <-ack:
		default:
			if disconnected {
				interrupted = c.closedError()
			} else if errors.Is(interrupted, context.DeadlineExceeded) {
				interrupted = errors.Join(ErrACKTimeout, interrupted)
			}
			return nil, fmt.Errorf("%w: %w", ErrUnconfirmed, interrupted)
		}
	}
	if result.Code != 0 {
		api := &APIError{Code: result.Code}
		if invalidSubscription(result.Code) {
			c.stop(api)
		}
		return nil, api
	}
	return result.Body, nil
}

// An APIError that stopped the connection (e.g. a rejected ping) belongs to
// that request alone. The supervisor can still inspect the original Err().
func (c *Client) closedError() error {
	if errors.Is(c.Err(), ErrReplaced) {
		return ErrReplaced
	}
	return ErrClosed
}

func (c *Client) startWrite(ctx context.Context, f frame, stepDeadline time.Time) error {
	select {
	case c.writeGate <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	case <-c.ctx.Done():
		return c.closedError()
	}
	if !strings.HasPrefix(f.Cmd, "aibot_upload_media_") {
		deadline, _ := ctx.Deadline()
		return c.writeFrame(ctx, f, deadline)
	}

	// A partial WebSocket frame cannot be abandoned without losing other
	// requests on the connection. Only the writer owns the gate until the
	// frame drains or the original step deadline expires. f.Body is already
	// marshaled and independent of the caller's file and reusable buffer.
	written := make(chan error, 1)
	go func() { written <- c.writeFrame(ctx, f, stepDeadline) }()
	select {
	case err := <-written:
		return err
	case <-ctx.Done():
	case <-c.ctx.Done():
	}
	// Let the usual ACK path resolve cancellation against an ACK already
	// received, and remember timed-out request IDs for late 846609 replies.
	return nil
}

func (c *Client) writeFrame(ctx context.Context, f frame, deadline time.Time) error {
	defer func() { <-c.writeGate }()
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.Err() != nil {
		return c.closedError()
	}
	if err := c.conn.SetWriteDeadline(deadline); err != nil {
		c.stop(errors.New("wecombot: set write deadline failed"))
		return c.closedError()
	}
	if acquire, ok := ctx.Value(writeGuardKey{}).(func() (func(), error)); ok {
		release, err := acquire()
		if release != nil {
			defer release()
		}
		if err != nil {
			return err
		}
	}
	if c.Err() != nil {
		return c.closedError()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := c.conn.WriteJSON(f); err != nil {
		c.stop(errors.New("wecombot: write failed"))
		return fmt.Errorf("%w: %w", ErrUnconfirmed, c.closedError())
	}
	return nil
}
