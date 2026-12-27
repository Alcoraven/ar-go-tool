package longconn

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func fixture(plain []byte) ([]byte, string) {
	key := bytes.Repeat([]byte{7}, 32)
	pad := 32 - len(plain)%32
	data := append(append([]byte{}, plain...), bytes.Repeat([]byte{byte(pad)}, pad)...)
	b, _ := aes.NewCipher(key)
	cipher.NewCBCEncrypter(b, key[:16]).CryptBlocks(data, data)
	return data, base64.RawStdEncoding.EncodeToString(key)
}
func TestDownloadPublishOnce(t *testing.T) {
	plain := bytes.Repeat([]byte("payload"), 10000)
	data, key := fixture(plain)
	ready := make(chan bool, 2)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ready <- true
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Write(data)
	}))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "new", "out")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	download := func() error { return DownloadFile(ctx, srv.URL, key, path) }
	a, b := async(download), async(download)
	take(t, ready)
	take(t, ready)
	close(release)
	x, y := take(t, a), take(t, b)
	if x != nil {
		x, y = y, x
	}
	if x != nil || !errors.Is(y, ErrFileExists) {
		t.Fatal(x, y)
	}
	mustIs(t, download(), ErrFileExists)
	got, err := os.ReadFile(path)
	check(t, err)
	files, err := os.ReadDir(filepath.Dir(path))
	check(t, err)
	if len(files) != 1 || !bytes.Equal(plain, got) || len(ready) > 0 {
		t.Fatal("wrong content or residue")
	}
}
func TestDownloadFailures(t *testing.T) {
	data, key := fixture([]byte("test"))
	var attempts atomic.Int32
	started := make(chan bool, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		switch r.URL.Path {
		case "/bad":
			w.WriteHeader(404)
		case "/short":
			w.Write(data[:len(data)-1])
		case "/cancel":
			w.Write(data)
			w.(http.Flusher).Flush()
			started <- true
			<-r.Context().Done()
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	path := filepath.Join(dir, "out")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mustIs(t, DownloadFile(ctx, srv.URL, "bad", path), ErrInvalidArgument)
	mustIs(t, DownloadFile(ctx, "file:///input", key, path), ErrInvalidArgument)
	for _, endpoint := range []string{"/bad", "/short"} {
		if err := DownloadFile(ctx, srv.URL+endpoint, key+"=", path); err == nil {
			t.Fatal(endpoint)
		}
	}
	ch := async(func() error { return DownloadFile(ctx, srv.URL+"/cancel", key, path) })
	take(t, started)
	cancel()
	mustIs(t, take(t, ch), context.Canceled)
	files, err := os.ReadDir(dir)
	check(t, err)
	if len(files) != 0 || attempts.Load() != 3 {
		t.Fatal("temporary file or retry", files, attempts.Load())
	}
}

// BUG-001：前缀恰好具有合法尾部时，也只能在 HTTP 正常结束后发布。
func TestDownloadRequiresCompleteResponse(t *testing.T) {
	plain := append(append(bytes.Repeat([]byte("x"), 31), 1), []byte("more content")...)
	data, key := fixture(plain)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/short":
			w.Header().Set("Content-Length", fmt.Sprint(len(data)))
			w.Write(data[:32])
		case "/chunk-cut":
			w.Write(data[:32])
			w.(http.Flusher).Flush()
			// 中断分块传输，不发送末尾的零长度块。
			panic(http.ErrAbortHandler)
		case "/chunk":
			w.Write(data[:7])
			w.(http.Flusher).Flush()
			w.Write(data[7:])
		default:
			w.Header().Set("Content-Length", fmt.Sprint(len(data)))
			w.Write(data)
		}
	}))
	defer srv.Close()
	for _, test := range []struct {
		path string
		cut  bool
	}{{"/short", true}, {"/chunk-cut", true}, {"/full", false}, {"/chunk", false}} {
		t.Run(test.path[1:], func(t *testing.T) {
			dir := t.TempDir()
			name := filepath.Join(dir, "out")
			err := DownloadFile(context.Background(), srv.URL+test.path, key, name)
			files, lsErr := os.ReadDir(dir)
			check(t, lsErr)
			if test.cut {
				if !errors.Is(err, io.ErrUnexpectedEOF) || len(files) != 0 {
					t.Fatalf("cut response: err=%v files=%v", err, files)
				}
				return
			}
			check(t, err)
			got, readErr := os.ReadFile(name)
			check(t, readErr)
			if !bytes.Equal(got, plain) || len(files) != 1 {
				t.Fatal("incomplete file or residue")
			}
		})
	}
}
