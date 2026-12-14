package arfilemgr

import (
	"errors"
	"fmt"
	"github.com/alcoraven/ar-go-tool/arfilemgr/internal"
	"time"

	"gorm.io/gorm"
)

// UploadFileInfo contains upload metadata for service callers.
type UploadFileInfo struct {
	FileCode        string
	SourceFileName  string
	SavePath        string
	UploadUserId    uint64
	UploadTimestamp int64
}

// RegisterUploadFile registers an existing file and returns its code and expiration time in Unix seconds.
// The caller owns the file and is responsible for cleanup, including on failure.
func (s *FileService) RegisterUploadFile(file *ManagedFile, sourceFileName string, userId uint64) (fileCode string, expireAt int64, err error) {
	savePath, err := file.validatedPath()
	if err != nil {
		return "", 0, err
	}
	fileCode, err = generateFileCode()
	if err != nil {
		return "", 0, err
	}
	timestamp := time.Now().Unix()
	if err = s.fileRepo.SaveUploadInfo(&internal.UploadFileList{
		FileCode:       fileCode,
		SourceFileName: sourceFileName,
		SavePath:       savePath,
		UserId:         userId,
		CreatedAt:      timestamp,
	}); err != nil {
		return "", 0, fmt.Errorf("save upload file: %w: %w", ErrDatabase, err)
	}
	return fileCode, timestamp + s.uploadFileTTLSeconds, nil
}

// GetUploadFileTTLSeconds returns the effective upload file-code validity period.
func (s *FileService) GetUploadFileTTLSeconds() int64 {
	return s.uploadFileTTLSeconds
}

func (s *FileService) GetUploadFileInfo(fileCode string, userId uint64) (*UploadFileInfo, error) {
	var fileInfo, err = s.fileRepo.GetUploadFileInfoByCode(fileCode)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, fmt.Errorf("query upload file: %w: %w", ErrFileCodeNotFound, err)
	}
	if err != nil {
		return nil, fmt.Errorf("query upload file: %w: %w", ErrDatabase, err)
	}
	if fileInfo == nil {
		return nil, ErrFileCodeNotFound
	}
	if fileInfo.UserId != userId {
		return nil, ErrFileUserMismatch
	}
	now := time.Now().Unix()
	if fileInfo.CreatedAt > now {
		return nil, fmt.Errorf("file record creation time is in the future (created_at=%d, now=%d): %w", fileInfo.CreatedAt, now, ErrService)
	}
	if fileInfo.CreatedAt <= now-s.uploadFileTTLSeconds {
		return nil, ErrFileExpired
	}
	path, _, err := checkPath(fileInfo.SavePath, false)
	if err != nil {
		return nil, err
	}
	return &UploadFileInfo{
		FileCode:        fileInfo.FileCode,
		SourceFileName:  fileInfo.SourceFileName,
		SavePath:        path,
		UploadUserId:    fileInfo.UserId,
		UploadTimestamp: fileInfo.CreatedAt,
	}, nil
}
