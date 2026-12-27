package media

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

var ErrExists = errors.New("media: file already exists")

// checkedBody 在传输层正常结束时再核对声明长度。未知长度的响应也必须正常读到 EOF。
type checkedBody struct {
	io.Reader
	remaining int64
}

func (b *checkedBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if b.remaining >= 0 && (err == nil || err == io.EOF) {
		b.remaining -= int64(n)
		if b.remaining < 0 {
			return n, errors.New("media: response exceeds Content-Length")
		}
		if err == io.EOF && b.remaining != 0 {
			return n, io.ErrUnexpectedEOF
		}
	}
	return n, err
}

// Download 使用链接专属密钥。错误不附带原始 URL，避免暴露下载凭证。
func Download(ctx context.Context, rawURL, aesKey, path string) (result error) {
	if ctx == nil || strings.TrimSpace(path) == "" || os.IsPathSeparator(path[len(path)-1]) || filepath.Base(path) == "." || filepath.Base(path) == ".." {
		return ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	key, err := decodeKey(aesKey)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil || req.URL.Hostname() == "" || req.URL.User != nil || (req.URL.Scheme != "https" && req.URL.Scheme != "http") {
		return ErrInvalid
	}
	if _, err = os.Lstat(path); err == nil {
		return ErrExists
	} else if !os.IsNotExist(err) {
		return err
	}
	dir := filepath.Dir(path)
	if err = os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("media: download request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("media: HTTP status %d", resp.StatusCode)
	}
	tmp, err := os.CreateTemp(dir, ".awb-download-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer func() {
		if cleanup := os.Remove(name); cleanup != nil && !os.IsNotExist(cleanup) {
			result = errors.Join(result, cleanup)
		}
	}()
	body := &checkedBody{Reader: resp.Body, remaining: resp.ContentLength}
	err = decrypt(ctx, tmp, body, key)
	closeErr := tmp.Close()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	// 同目录硬链接原子发布，目标已被其他下载创建时失败，不使用会覆盖目标的 Rename。
	if err = os.Link(name, path); os.IsExist(err) {
		return ErrExists
	}
	return err
}
