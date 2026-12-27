package media

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestUploadStopsOnFirstFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sample.txt")
	if err := os.WriteFile(path, []byte("hello!"), 0600); err != nil {
		t.Fatal(err)
	}
	const initCmd = "aibot_upload_media_init"
	const chunkCmd = "aibot_upload_media_chunk"
	const finishCmd = "aibot_upload_media_finish"
	rejected := errors.New("rejected")
	for _, tc := range []struct {
		name   string
		failAt string
		reply  string
		cause  error
	}{
		{"init rejection", initCmd, "", rejected},
		{"chunk rejection", chunkCmd, "", rejected},
		{"finish rejection", finishCmd, "", rejected},
		{"invalid init JSON", initCmd, "{", nil},
		{"empty upload id", initCmd, `{"upload_id":" "}`, nil},
		{"invalid finish JSON", finishCmd, "{", nil},
		{"missing media id", finishCmd, `{}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failed := false
			send := func(_ context.Context, cmd string, _ any) (json.RawMessage, error) {
				if failed {
					t.Fatalf("unexpected follow-up command %s", cmd)
				}
				if cmd == tc.failAt {
					failed = true
					return json.RawMessage(tc.reply), tc.cause
				}
				switch cmd {
				case initCmd:
					return json.RawMessage(`{"upload_id":"upload"}`), nil
				case chunkCmd:
					return nil, nil
				default:
					t.Fatalf("unexpected upload step %s", cmd)
					return nil, nil
				}
			}
			id, err := Upload(context.Background(), path, "", send)
			if !failed || id != "" || err == nil || (tc.cause != nil && !errors.Is(err, tc.cause)) {
				t.Fatalf("failed=%v, id=%q, err=%v", failed, id, err)
			}
		})
	}
}

func TestUploadSourceOrContextChanged(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
	}{
		{"same size and mtime", errChanged},
		{"canceled after init", context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "sample.txt")
			if err := os.WriteFile(path, []byte("hello!"), 0600); err != nil {
				t.Fatal(err)
			}
			original, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			calls := 0
			send := func(_ context.Context, cmd string, _ any) (json.RawMessage, error) {
				calls++
				if calls != 1 || cmd != "aibot_upload_media_init" {
					t.Fatalf("sent after source change or cancellation: %s", cmd)
				}
				if tc.cause == context.Canceled {
					cancel()
				} else {
					if err := os.WriteFile(path, []byte("world!"), 0600); err != nil {
						t.Fatal(err)
					}
					if err := os.Chtimes(path, original.ModTime(), original.ModTime()); err != nil {
						t.Fatal(err)
					}
					current, err := os.Stat(path)
					if err != nil || !sameSource(original, current) {
						t.Fatalf("source metadata changed: %v", err)
					}
				}
				return json.RawMessage(`{"upload_id":"upload"}`), nil
			}
			id, err := Upload(ctx, path, "", send)
			if calls != 1 || id != "" || !errors.Is(err, tc.cause) {
				t.Fatalf("calls=%d, id=%q, err=%v", calls, id, err)
			}
		})
	}
}
