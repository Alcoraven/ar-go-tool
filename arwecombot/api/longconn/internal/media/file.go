// Package media 提供独立的文件与素材处理，不持有 Client 或 WebSocket。
package media

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	chunkSize = 512 * 1024
	maxSize   = 20 * 1024 * 1024
)

var (
	ErrInvalid = errors.New("media: invalid file parameters")
	errChanged = errors.New("media: source file changed")
)

func ValidID(id string) bool {
	return strings.TrimSpace(id) != "" && utf8.ValidString(id) && !strings.ContainsRune(id, utf8.RuneError)
}

func uploadName(path, name string) (string, error) {
	if name == "" {
		name = filepath.Base(path)
	}
	if !ValidID(name) || len(name) > 256 || name == "." || name == ".." || strings.ContainsAny(name, "/\\") || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return "", ErrInvalid
	}
	return name, nil
}

func sameSource(info, current os.FileInfo) bool {
	return os.SameFile(info, current) && info.Size() == current.Size() && info.ModTime().Equal(current.ModTime())
}

// ValidateSource 供没有可发送目标的批次校验公共参数，不读取文件内容或发起上传。
func ValidateSource(path, name string) error {
	if _, err := uploadName(path, name); err != nil {
		return err
	}
	_, err := sourceInfo(path)
	return err
}

func sourceInfo(path string) (os.FileInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() < 5 || info.Size() > maxSize {
		return nil, ErrInvalid
	}
	return info, nil
}

func openSource(path string) (*os.File, os.FileInfo, error) {
	info, err := sourceInfo(path)
	if err != nil {
		return nil, nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	current, err := f.Stat()
	if err != nil || !sameSource(info, current) {
		f.Close()
		if err != nil {
			return nil, nil, err
		}
		return nil, nil, errChanged
	}
	return f, info, nil
}
