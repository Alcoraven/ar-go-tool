package media

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
)

// Request 由主包负责请求标识、写入控制与 ACK。
type Request func(context.Context, string, any) (json.RawMessage, error)

func block(buf []byte, size int64, index int) []byte {
	left := size - int64(index)*chunkSize
	if left < int64(len(buf)) {
		return buf[:left]
	}
	return buf
}

// 第一遍记录协议要求的 MD5 和各片摘要。第二遍传片时同时检测同尺寸内容变化。
func digest(ctx context.Context, f *os.File, size int64, buf []byte) (string, [][md5.Size]byte, error) {
	sums := make([][md5.Size]byte, (size+chunkSize-1)/chunkSize)
	h := md5.New()
	for i := range sums {
		if err := ctx.Err(); err != nil {
			return "", nil, err
		}
		b := block(buf, size, i)
		if _, err := io.ReadFull(f, b); err != nil {
			return "", nil, err
		}
		h.Write(b)
		sums[i] = md5.Sum(b)
	}
	_, err := f.Seek(0, io.SeekStart)
	return hex.EncodeToString(h.Sum(nil)), sums, err
}

func Upload(ctx context.Context, path, name string, send Request) (string, error) {
	name, err := uploadName(path, name)
	if err != nil {
		return "", err
	}
	f, info, err := openSource(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	check := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		current, err := os.Stat(path)
		if err != nil {
			return err
		}
		if !sameSource(info, current) {
			return errChanged
		}
		return nil
	}
	size := info.Size()
	n := int64(chunkSize)
	if size < n {
		n = size
	}
	buf := make([]byte, n)
	md5sum, sums, err := digest(ctx, f, size, buf)
	if err != nil {
		return "", err
	}
	if err = check(); err != nil {
		return "", err
	}
	raw, err := send(ctx, "aibot_upload_media_init", map[string]any{
		"type": "file", "filename": name, "total_size": size, "total_chunks": len(sums), "md5": md5sum,
	})
	if err != nil {
		return "", err
	}
	var init struct {
		ID string `json:"upload_id"`
	}
	if json.Unmarshal(raw, &init) != nil || !ValidID(init.ID) {
		return "", errors.New("media: missing upload_id")
	}
	for i, sum := range sums {
		if err = check(); err != nil {
			return "", err
		}
		b := block(buf, size, i)
		if _, err = io.ReadFull(f, b); err != nil {
			return "", err
		}
		if md5.Sum(b) != sum {
			return "", errChanged
		}
		// encoding/json 将这一片 []byte 编为 Base64，应答返回后再复用缓冲。
		_, err = send(ctx, "aibot_upload_media_chunk", map[string]any{"upload_id": init.ID, "chunk_index": i, "base64_data": b})
		if err != nil {
			return "", err
		}
	}
	if err = check(); err != nil {
		return "", err
	}
	raw, err = send(ctx, "aibot_upload_media_finish", map[string]string{"upload_id": init.ID})
	if err != nil {
		return "", err
	}
	var finish struct {
		ID string `json:"media_id"`
	}
	if json.Unmarshal(raw, &finish) != nil || !ValidID(finish.ID) {
		return "", errors.New("media: missing media_id")
	}
	return finish.ID, nil
}
