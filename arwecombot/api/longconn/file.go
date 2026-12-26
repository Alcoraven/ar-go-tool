package longconn

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	fileChunkSize = 512 * 1024
	maxFileSize   = 20 * 1024 * 1024
	uploadTimeout = 120 * time.Second
)

var errFileChanged = errors.New("wecombot: source file changed during upload")

func sameSource(before, after os.FileInfo) bool {
	return os.SameFile(before, after) && before.Size() == after.Size() && before.ModTime().Equal(after.ModTime())
}

func uploadName(path, name string) (string, error) {
	if name == "" {
		name = filepath.Base(path)
	} else if filepath.Ext(name) == "" && strings.TrimSpace(name) != "" {
		name += filepath.Ext(path)
	}
	if !utf8.ValidString(name) || strings.TrimSpace(name) == "" || name == "." || name == ".." ||
		strings.ContainsAny(name, "/\\") || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return "", errors.New("wecombot: invalid upload name")
	}
	return name, nil
}

// PTS includes the whole-file MD5 in the initialization request. Keep one
// digest per chunk to detect same-size edits before sending the changed bytes.
func (c *Client) fileChecksums(ctx context.Context, file *os.File, size int64, buf []byte) (string, [][md5.Size]byte, error) {
	checks := make([][md5.Size]byte, (size+fileChunkSize-1)/fileChunkSize)
	hash := md5.New()
	for i := range checks {
		if err := c.checkUpload(ctx); err != nil {
			return "", nil, err
		}
		block := buf[:min(size-int64(i)*fileChunkSize, fileChunkSize)]
		if _, err := io.ReadFull(file, block); err != nil {
			return "", nil, err
		}
		hash.Write(block)
		checks[i] = md5.Sum(block)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return "", nil, err
	}
	return hex.EncodeToString(hash.Sum(nil)), checks, nil
}

// UploadFile uploads one local file on this subscription. Waiting for another
// upload consumes the same deadline as reading the file and awaiting ACKs.
func (c *Client) UploadFile(ctx context.Context, filePath, fileName string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, uploadTimeout)
	defer cancel()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-c.ctx.Done():
		return "", c.closedError()
	case c.uploadGate <- struct{}{}:
		defer func() { <-c.uploadGate }()
	}

	if err := c.checkUpload(ctx); err != nil {
		return "", err
	}
	name, err := uploadName(filePath, fileName)
	if err != nil {
		return "", err
	}
	// Opening a pipe may block indefinitely even before the first read.
	source, err := os.Stat(filePath)
	if err != nil {
		return "", err
	}
	size := source.Size()
	if !source.Mode().IsRegular() || size < 1 || size > maxFileSize {
		return "", errors.New("wecombot: expected a nonempty regular file of at most 20 MiB")
	}
	file, err := os.Open(filePath)
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	if !sameSource(source, info) {
		return "", errFileChanged
	}

	buf := make([]byte, min(size, fileChunkSize))
	digest, checks, err := c.fileChecksums(ctx, file, size, buf)
	if err != nil {
		return "", err
	}
	check := func() error {
		if err := c.checkUpload(ctx); err != nil {
			return err
		}
		current, err := os.Stat(filePath)
		if err != nil {
			return err
		}
		if !sameSource(info, current) {
			return errFileChanged
		}
		return nil
	}
	if err := check(); err != nil {
		return "", err
	}
	body, err := c.requestWithBody(ctx, "aibot_upload_media_init", newID(), map[string]any{
		"type": "file", "filename": name, "total_size": size, "total_chunks": len(checks), "md5": digest,
	})
	if err != nil {
		return "", err
	}
	var init struct {
		UploadID string `json:"upload_id"`
	}
	if json.Unmarshal(body, &init) != nil || !ValidMediaID(init.UploadID) {
		return "", errors.New("wecombot: missing upload_id in initialization ACK")
	}

	for i, sum := range checks {
		if err := check(); err != nil {
			return "", err
		}
		block := buf[:min(size-int64(i)*fileChunkSize, fileChunkSize)]
		if _, err := io.ReadFull(file, block); err != nil {
			return "", err
		}
		if md5.Sum(block) != sum {
			return "", errFileChanged
		}
		// encoding/json base64-encodes exactly the bytes in the slice.
		if err := c.request(ctx, "aibot_upload_media_chunk", newID(), map[string]any{
			"upload_id": init.UploadID, "chunk_index": i, "base64_data": block,
		}); err != nil {
			return "", err
		}
	}
	if err := check(); err != nil {
		return "", err
	}
	body, err = c.requestWithBody(ctx, "aibot_upload_media_finish", newID(), map[string]string{"upload_id": init.UploadID})
	if err != nil {
		return "", err
	}
	var finish struct {
		MediaID string `json:"media_id"`
	}
	if json.Unmarshal(body, &finish) != nil || !ValidMediaID(finish.MediaID) {
		return "", errors.New("wecombot: missing media_id in completion ACK")
	}
	return finish.MediaID, nil
}

func (c *Client) checkUpload(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.Err() != nil {
		return c.closedError()
	}
	return nil
}

// ValidMediaID checks an opaque ID without normalizing its contents.
func ValidMediaID(id string) bool {
	return strings.TrimSpace(id) != "" && utf8.ValidString(id) && !strings.ContainsRune(id, utf8.RuneError)
}

// SendFile pushes an existing media ID to a single chat, without any local I/O.
func (c *Client) SendFile(ctx context.Context, kind ChatType, id, mediaID string) error {
	if (kind != SingleChat && kind != GroupChat) || !ValidChatID(id) || !ValidMediaID(mediaID) {
		return errors.New("wecombot: invalid file push")
	}
	return c.request(ctx, "aibot_send_msg", newID(), map[string]any{
		"chat_type": kind, "chatid": id, "msgtype": "file", "file": map[string]string{"media_id": mediaID},
	})
}
