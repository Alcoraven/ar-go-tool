package longconn

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestOptions(t *testing.T) {
	good := WithCredentials("bot", "private")
	if c, err := NewClient(); c != nil || !errors.Is(err, ErrConfig) {
		t.Fatal(c, err)
	}
	for i, o := range []Option{nil, WithCredentials("", "s"), WithCredentials("a", " "), WithEndpoint(""), WithEndpoint("http://localhost"), WithEndpoint("ws://other.test"), WithEndpoint("wss://a:b@example.com"), WithEndpoint("wss://example.com:65536"), WithEndpoint("wss://example.com#f"),
		WithDialTimeout(0), WithHeartbeatInterval(-1), WithHeartbeatACKTimeout(0), WithHeartbeatFailureThreshold(0),
		WithMaxReconnectAttempts(0), WithMaxReconnectAttempts(-2), WithReconnectInterval(2, 1), WithReconnectInterval(0, 1),
		WithWriteTimeout(0), WithACKTimeout(-1), WithMaxSendRetries(-1), WithCallbackConcurrency(0), WithCallbackQueueSize(0), WithChannelBufferSize(-1), WithUploadTimeout(0)} {
		if c, err := NewClient(good, o); c != nil || !errors.Is(err, ErrConfig) {
			t.Errorf("invalid %d: %v %v", i, c, err)
		}
	}
	c, err := NewClient(WithCredentials("", ""), good, WithEndpoint("ws://[::1]:8888"), WithAutoReconnect(false), WithMaxSendRetries(-1), WithMaxSendRetries(0))
	if err != nil || c.cfg.botID != "bot" || c.cfg.autoReconnect || c.cfg.maxSendRetries != 0 {
		t.Fatal(err)
	}
	d, err := NewClient(good)
	if err != nil || d.Connected() || d.Status() != ClientInitialized || !d.ConnectedAt().IsZero() || d.Err() != nil || d.ReconnectCount() != 0 || d.TotalReconnectCount() != 0 {
		t.Fatal("initial status", err)
	}
	s := time.Second
	want := config{botID: "bot", secret: "private", endpoint: "wss://openws.work.weixin.qq.com", dialTimeout: 8 * s, heartbeatInterval: 30 * s, heartbeatACKTimeout: 5 * s, heartbeatFailureThreshold: 2, autoReconnect: true, maxReconnectAttempts: -1, reconnectInitial: s, reconnectMax: 60 * s, writeTimeout: 5 * s, ackTimeout: 5 * s, maxSendRetries: 3, callbackConcurrency: 20, callbackQueueSize: 64, channelBufferSize: 64, uploadTimeout: 120 * s}
	if d.cfg != want {
		t.Errorf("unexpected defaults: %+v", d.cfg)
	}
	var api *APIError
	err = fmt.Errorf("test: %w", &APIError{123, "private"})
	if !errors.As(err, &api) || api.Code != 123 || api.Msg != "private" || strings.Contains(err.Error(), "private") {
		t.Fatal(err)
	}
}
