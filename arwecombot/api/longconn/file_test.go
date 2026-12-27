package longconn

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	initUpload   = "aibot_upload_media_init"
	chunkUpload  = "aibot_upload_media_chunk"
	finishUpload = "aibot_upload_media_finish"
)

func uploadSample(t *testing.T, size int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sample.bin")
	f, err := os.Create(path)
	check(t, err)
	check(t, f.Truncate(int64(size)))
	check(t, f.Close())
	return path
}

func acceptUpload(t *testing.T, m *mockQW, in incoming, size int) {
	t.Helper()
	const chunk = 512 * 1024
	b := decode[map[string]any](t, in.Body)
	count := (size + chunk - 1) / chunk
	if int(b["total_size"].(float64)) != size || int(b["total_chunks"].(float64)) != count || b["filename"] != "sample.bin" || b["type"] != "file" {
		t.Fatal(b)
	}
	check(t, in.ack(0, map[string]string{"upload_id": "upload"}))
	h := md5.New()
	for i := 0; i < count; i++ {
		part := m.next(t, chunkUpload)
		d := decode[struct {
			ID    string `json:"upload_id"`
			Index int    `json:"chunk_index"`
			Bytes []byte `json:"base64_data"`
		}](t, part.Body)
		expected := size - i*chunk
		if expected > chunk {
			expected = chunk
		}
		if d.Index != i || d.ID != "upload" || len(d.Bytes) != expected {
			t.Fatal(i, d.ID, len(d.Bytes))
		}
		h.Write(d.Bytes)
		check(t, part.ack(0, nil))
	}
	if b["md5"] != hex.EncodeToString(h.Sum(nil)) {
		t.Fatal("md5")
	}
	end := m.next(t, finishUpload)
	if decode[map[string]string](t, end.Body)["upload_id"] != "upload" {
		t.Fatal("bad upload_id")
	}
	check(t, end.ack(0, map[string]string{"media_id": "media"}))
}
func acceptFile(t *testing.T, m *mockQW, cmd string) {
	t.Helper()
	in := m.next(t, cmd)
	b := decode[map[string]any](t, in.Body)
	if b["file"].(map[string]any)["media_id"] != "media" {
		t.Fatal(b)
	}
	check(t, in.ack(0, nil))
}

func TestUploadBoundaries(t *testing.T) {
	m := mockServer(t)
	c := newTestClient(t, m)
	dialTest(t, c, m)
	ctx := context.Background()
	for _, size := range []int{1, 4, 5, 20 << 20, 20<<20 + 1} {
		path := uploadSample(t, size)
		for _, mode := range []string{"upload", "send", "reply"} {
			ch := async(func() error {
				switch mode {
				case "send":
					rs, err := c.SendFile(ctx, []ChatTarget{User("u"), Group("g")}, LocalFile(path, ""))
					if err != nil {
						return err
					}
					return errors.Join(rs[0].Err, rs[1].Err)
				case "reply":
					return c.ReplyFile(ctx, original("r"), LocalFile(path, "")).Err
				default:
					id, err := c.UploadFile(ctx, path, "")
					if err == nil && id != "media" {
						return errors.New("incorrect media_id")
					}
					return err
				}
			})
			if size < 5 || size > 20<<20 {
				mustIs(t, take(t, ch), ErrInvalidArgument)
				if len(m.recv) != 0 {
					t.Fatal("invalid file was sent")
				}
				continue
			}
			acceptUpload(t, m, m.next(t, initUpload), size)
			switch mode {
			case "send":
				acceptFile(t, m, cmdSend)
				acceptFile(t, m, cmdSend)
			case "reply":
				acceptFile(t, m, cmdReply)
			}
			check(t, take(t, ch))
		}
	}
}

func TestFilePreparation(t *testing.T) {
	m := mockServer(t)
	c := newTestClient(t, m)
	dialTest(t, c, m)
	path := uploadSample(t, 512*1024+5)
	ctx := context.Background()
	msg := original("r")
	ch := async(func() SendResult { return c.ReplyFile(ctx, msg, LocalFile(path, "")) })
	in := m.next(t, initUpload)
	if len(c.slots) != 0 {
		t.Fatal("upload held target slot")
	}
	op, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	defer cancel()
	_, err := c.UploadFile(op, path, "")
	mustIs(t, err, context.DeadlineExceeded)
	text := async(func() SendResult { return c.ReplyMarkdown(ctx, msg, "first") })
	check(t, m.next(t, cmdReply).ack(0, nil))
	check(t, take(t, text).Err)
	acceptUpload(t, m, in, 512*1024+5)
	acceptFile(t, m, cmdReply)
	check(t, take(t, ch).Err)
	b := batchCall(func() ([]SendResult, error) { return c.SendFile(ctx, []ChatTarget{User("u")}, UploadedFile("media")) })
	acceptFile(t, m, cmdSend)
	check(t, take(t, b).err)
	for _, name := range []string{"..", "bad/name", strings.Repeat("x", 257)} {
		_, err := c.UploadFile(ctx, path, name)
		mustIs(t, err, ErrInvalidArgument)
	}
}

func TestUploadFailure(t *testing.T) {
	m := mockServer(t)
	c := newTestClient(t, m)
	dialTest(t, c, m)
	path := uploadSample(t, 32)
	for _, change := range []bool{false, true} {
		ch := batchCall(func() ([]SendResult, error) {
			return c.SendFile(context.Background(), []ChatTarget{User("u"), Group("g")}, LocalFile(path, ""))
		})
		in := m.next(t, initUpload)
		if change {
			check(t, os.WriteFile(path, []byte("changed"), 0600))
			check(t, in.ack(0, map[string]string{"upload_id": "upload"}))
		} else {
			check(t, in.ack(400, nil))
		}
		got := take(t, ch)
		if got.err == nil || got.results != nil || len(m.recv) > 0 {
			t.Fatal("partial execution", got)
		}
	}
}

func TestQuotaBeforeFilePreparation(t *testing.T) {
	m := mockServer(t)
	c := newTestClient(t, m)
	dialTest(t, c, m)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	target := User("u")
	for i := 0; i < 29; i++ {
		if !c.limiter.Allow(target.quotaKey(), time.Now()) {
			t.Fatal("quota setup")
		}
	}
	msg := original("last")
	last := async(func() SendResult { return c.ReplyMarkdown(ctx, msg, "last") })
	in := m.next(t, cmdReply)
	// 第 30 次尚未确认，但额度已经用完。后续请求不等同 ID 的前一笔。
	short, stop := context.WithTimeout(ctx, 250*time.Millisecond)
	defer stop()
	mustIs(t, c.ReplyMarkdown(short, msg, "over").Err, ErrRateLimited)
	_, newStream := c.ReplyStream(short, msg, "over")
	mustIs(t, newStream.Err, ErrRateLimited)
	check(t, in.ack(0, nil))
	check(t, take(t, last).Err)
	local := LocalFile(uploadSample(t, 5), "")
	mustIs(t, c.ReplyFile(ctx, msg, local).Err, ErrRateLimited)
	rs, err := c.SendFile(ctx, []ChatTarget{target, {}, target}, local)
	check(t, err)
	mustIs(t, rs[0].Err, ErrRateLimited)
	mustIs(t, rs[1].Err, ErrInvalidArgument)
	mustIs(t, rs[2].Err, ErrRateLimited)
	_, err = c.SendFile(ctx, []ChatTarget{target}, LocalFile(uploadSample(t, 4), ""))
	mustIs(t, err, ErrInvalidArgument)
	if len(m.recv) != 0 {
		t.Fatal("uploaded with no eligible target")
	}
	// 即使用户额度耗尽，同 ID 的群仍然可以使用本批共用素材。
	mixed := batchCall(func() ([]SendResult, error) { return c.SendFile(ctx, []ChatTarget{target, Group("u")}, local) })
	acceptUpload(t, m, m.next(t, initUpload), 5)
	acceptFile(t, m, cmdSend)
	got := take(t, mixed)
	check(t, got.err)
	mustIs(t, got.results[0].Err, ErrRateLimited)
	check(t, got.results[1].Err)
	if len(m.recv) != 0 {
		t.Fatal("extra file or upload")
	}
}

func TestFileQuotaAfterUploadQueue(t *testing.T) {
	for _, tc := range []struct {
		mode     string
		size     int
		name     string
		batchErr error
	}{
		{"reply", 5, "", nil},
		{"batch", 5, "", nil},
		{"mixed", 5, "", nil},
		{"short", 4, "", ErrInvalidArgument},
		{"oversize", 20<<20 + 1, "", ErrInvalidArgument},
		{"bad_name", 5, "folder/name", ErrInvalidArgument},
		{"missing", 5, "", os.ErrNotExist},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			m := mockServer(t)
			c := newTestClient(t, m)
			dialTest(t, c, m)
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			user := User("u")
			for i := 0; i < 29; i++ {
				if !c.limiter.Allow(user.quotaKey(), time.Now()) {
					t.Fatal("quota setup")
				}
			}
			file := LocalFile(uploadSample(t, tc.size), tc.name)
			holdPath := uploadSample(t, 5)
			// 独立上传占住名额，使文件发送通过预检后停在上传队列中。
			first := async(func() error { _, err := c.UploadFile(ctx, holdPath, ""); return err })
			held := m.next(t, initUpload)
			queued := queueSignal{ctx, make(chan struct{}, 1)}
			msg := original("same")
			targets := []ChatTarget{user, {}, user}
			if tc.mode == "mixed" {
				targets = append(targets, Group("u"))
			}
			call := batchCall(func() ([]SendResult, error) {
				if tc.mode == "reply" {
					return []SendResult{c.ReplyFile(queued, msg, file)}, nil
				}
				return c.SendFile(queued, targets, file)
			})
			take(t, queued.waiting)
			if tc.mode == "missing" {
				// 即使入队时文件有效，等待期间源文件也可能已被移走。
				check(t, os.Remove(file.path))
			}
			// 同 ReqID 的文本仍能用掉最后一份额度。上传没有预扣或占用回复位置。
			last := async(func() SendResult { return c.ReplyMarkdown(ctx, msg, "last") })
			check(t, m.next(t, cmdReply).ack(0, nil))
			check(t, take(t, last).Err)
			acceptUpload(t, m, held, 5)
			check(t, take(t, first))
			if tc.mode == "mixed" {
				acceptUpload(t, m, m.next(t, initUpload), 5)
				acceptFile(t, m, cmdSend)
			}
			got := take(t, call)
			if tc.batchErr != nil {
				// 排队中用完额度和入口就已超限时，公共错误必须一致，均不返回目标结果。
				again, err := c.SendFile(ctx, targets, file)
				mustIs(t, err, tc.batchErr)
				mustIs(t, got.err, tc.batchErr)
				if got.results != nil || again != nil || len(m.recv) != 0 {
					t.Fatal("invalid source produced results or frames", got.results, again)
				}
				return
			}
			check(t, got.err)
			if len(m.recv) != 0 {
				t.Fatal("unexpected upload or send")
			}
			if tc.mode == "reply" {
				mustIs(t, got.results[0].Err, ErrRateLimited)
				if got.results[0].ReqID != msg.ReqID || got.results[0].Target != user {
					t.Fatal(got.results)
				}
				return
			}
			if len(got.results) != len(targets) {
				t.Fatal(got.results)
			}
			for i, target := range targets {
				r := got.results[i]
				if r.Target != target || (r.ReqID != "") != (target == Group("u")) {
					t.Fatal(i, r)
				}
			}
			mustIs(t, got.results[0].Err, ErrRateLimited)
			mustIs(t, got.results[1].Err, ErrInvalidArgument)
			mustIs(t, got.results[2].Err, ErrRateLimited)
			if tc.mode == "mixed" {
				check(t, got.results[3].Err)
			}
		})
	}
}
