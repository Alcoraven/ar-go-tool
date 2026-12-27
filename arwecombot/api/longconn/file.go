package longconn

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/alcoraven/ar-go-tool/arwecombot/api/longconn/internal/media"
)

// File 仅描述素材来源。实际调用时才访问文件或检查 MediaID。
type File struct {
	path, name, id string
	local          bool
}

func LocalFile(path, name string) File { return File{path: path, name: name, local: true} }
func UploadedFile(mediaID string) File { return File{id: mediaID} }
func ValidMediaID(id string) bool      { return media.ValidID(id) }

// DownloadFile 独立于 Client。调用方负责授权、保存位置和 Context 超时。
// 仅在文件完整解密后发布，目标文件系统需支持同目录硬链接。
func DownloadFile(ctx context.Context, url, aesKey, savePath string) error {
	err := media.Download(ctx, url, aesKey, savePath)
	switch {
	case errors.Is(err, media.ErrInvalid):
		return errors.Join(ErrInvalidArgument, err)
	case errors.Is(err, media.ErrExists):
		return ErrFileExists
	default:
		return err
	}
}

// UploadFile 上传普通文件，排队、摘要、分片和合并共用一次超时。
func (c *Client) UploadFile(ctx context.Context, filePath, fileName string) (string, error) {
	return c.prepareFile(ctx, LocalFile(filePath, fileName), nil)
}

// 独立上传没有发送目标。回复和批量发送在取得上传名额后复核，写入消息时才扣额。
func (c *Client) prepareFile(ctx context.Context, f File, results []SendResult) (string, error) {
	if !f.local {
		if !ValidMediaID(f.id) {
			return "", ErrInvalidArgument
		}
		return f.id, nil
	}
	if f.path == "" {
		return "", ErrInvalidArgument
	}
	if err := c.checkRequest(ctx, ""); err != nil {
		return "", err
	}
	op, cancel := context.WithTimeout(ctx, c.cfg.uploadTimeout)
	defer cancel()
	select {
	case <-op.Done():
		return "", op.Err()
	case <-c.stopping:
		return "", ErrClosed
	case c.upload <- struct{}{}:
		defer func() { <-c.upload }()
	}
	if err := c.checkRequest(op, ""); err != nil {
		return "", err
	}
	if results != nil && !c.recheckFileTargets(results) {
		return "", ErrRateLimited
	}
	id, err := media.Upload(op, f.path, f.name, func(ctx context.Context, cmd string, body any) (json.RawMessage, error) {
		out := c.dispatch(ctx, request{cmd: cmd, id: newID(), body: body}, false)
		return out.body, out.err
	})
	if errors.Is(err, media.ErrInvalid) {
		return "", errors.Join(ErrInvalidArgument, err)
	}
	return id, err
}

func (c *Client) recheckFileTargets(results []SendResult) bool {
	eligible := false
	for i := range results {
		r := &results[i]
		if r.Err != nil {
			continue
		}
		if c.limited(r.Target) {
			r.Err = ErrRateLimited
		} else {
			eligible = true
		}
	}
	return eligible
}

func fileBody(id string) map[string]any {
	return map[string]any{"msgtype": "file", "file": map[string]string{"media_id": id}}
}

// SendFile 的本地文件整批上传一次，复用已有 MediaID 时不执行上传。
// 即使全部目标受限，公共文件校验失败也返回方法级错误和 nil 结果。
func (c *Client) SendFile(ctx context.Context, targets []ChatTarget, file File) ([]SendResult, error) {
	if file.local && file.path == "" || !file.local && !ValidMediaID(file.id) {
		return nil, ErrInvalidArgument
	}
	results, eligible, err := c.planBatch(ctx, targets)
	if err != nil {
		return nil, err
	}
	if eligible {
		id, err := c.prepareFile(ctx, file, results)
		if err == nil {
			return c.sendBatch(ctx, results, func() (map[string]any, string) { return fileBody(id), "" })
		}
		if err != ErrRateLimited {
			return nil, err
		}
	}
	// 初检或排队后发现无可发目标时，只校验共用文件，不读内容、不上传。
	if file.local {
		err := media.ValidateSource(file.path, file.name)
		if errors.Is(err, media.ErrInvalid) {
			return nil, errors.Join(ErrInvalidArgument, err)
		}
		if err != nil {
			return nil, err
		}
	}
	return results, nil
}

// ReplyFile 上传阶段不占用原消息 ReqID。
func (c *Client) ReplyFile(ctx context.Context, msg Message, file File) SendResult {
	r, until := c.prepareReply(ctx, msg)
	if r.Err != nil {
		return r
	}
	op, cancel := context.WithDeadline(ctx, until)
	defer cancel()
	id, err := c.prepareFile(op, file, []SendResult{r})
	if err != nil {
		r.Err = err
		return r
	}
	return c.reply(ctx, r, until, fileBody(id))
}
