package arfilemgr

import (
	"errors"
	"fmt"
	"github.com/alcoraven/ar-go-tool/arfilemgr/internal"
	"os"
	"path/filepath"
	"time"

	"gorm.io/gorm"
)

type DownloadFile struct {
	File     *os.File
	FileName string
	Size     int64
}

// RegisterDownloadFile registers a completed file and returns its download code.
// The caller must close the file before registration and must not overwrite or
// reuse its path while the code is valid. Cleanup remains the caller's responsibility.
func (s *FileService) RegisterDownloadFile(file *ManagedFile, userId uint64) (fileCode string, err error) {
	savePath, err := file.validatedPath()
	if err != nil {
		return "", err
	}
	fileCode, err = generateFileCode()
	if err != nil {
		return "", err
	}
	if err = s.fileRepo.SaveDownloadInfo(&internal.DownloadFileList{
		FileCode:  fileCode,
		CreatedAt: time.Now().Unix(),
		UserId:    userId,
		SavePath:  savePath,
	}); err != nil {
		return "", fmt.Errorf("register download file: %w: %w", ErrDatabase, err)
	}
	return fileCode, nil
}

// AcquireDownloadFile opens an authorized download file and consumes its download code.
// The caller must authenticate the user before invoking this method.
// The caller must close File. A successful claim is never restored on disconnect.
func (s *FileService) AcquireDownloadFile(fileCode string, userId uint64) (*DownloadFile, error) {
	record, err := s.fileRepo.GetDownloadFileInfoByCode(fileCode)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, fmt.Errorf("query download file: %w: %w", ErrFileCodeNotFound, err)
	}
	if err != nil {
		return nil, fmt.Errorf("query download file: %w: %w", ErrDatabase, err)
	}
	if err := s.checkDownloadFileState(record, userId, time.Now().Unix()); err != nil {
		return nil, err
	}
	filePath, info, err := checkPath(record.SavePath, false)
	if err != nil {
		return nil, fmt.Errorf("check download file: %w: %w", ErrService, err)
	}
	file, err := os.Open(filePath)
	if err != nil {
		return nil, fmt.Errorf("open download file: %w: %w", ErrService, fileAccessError(err))
	}
	claimed := false
	defer func() {
		if !claimed {
			_ = file.Close()
		}
	}()
	openedInfo, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat opened download file: %w: %w", ErrService, fileAccessError(err))
	}
	if !openedInfo.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %w", ErrService, ErrInvalidFileType)
	}
	if !os.SameFile(info, openedInfo) {
		return nil, fmt.Errorf("opened download file identity changed: %w: %w", ErrService, ErrFileAccess)
	}
	// Recheck expiration in the database after opening, as time may have elapsed.
	now := time.Now().Unix()
	ok, err := s.fileRepo.ConsumeDownloadFile(fileCode, userId, now, now-s.downloadFileTTLSeconds)
	if err != nil {
		return nil, fmt.Errorf("consume download file: %w: %w", ErrDatabase, err)
	}
	if !ok {
		// A competing download or expiration may have changed the claim state.
		record, err := s.fileRepo.GetDownloadFileInfoByCode(fileCode)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, fmt.Errorf("recheck download file: %w: %w", ErrFileCodeNotFound, err)
		}
		if err != nil {
			return nil, fmt.Errorf("recheck download file: %w: %w", ErrDatabase, err)
		}
		if err := s.checkDownloadFileState(record, userId, time.Now().Unix()); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("download code was not consumed although the rechecked record is eligible: %w", ErrService)
	}
	claimed = true
	return &DownloadFile{File: file, FileName: filepath.Base(filePath), Size: openedInfo.Size()}, nil
}

// Check ownership before revealing consumption or expiration state.
func (s *FileService) checkDownloadFileState(record *internal.DownloadFileList, userId uint64, now int64) error {
	if record == nil {
		return ErrFileCodeNotFound
	}
	if record.UserId != userId {
		return ErrFileUserMismatch
	}
	if record.CreatedAt > now {
		return fmt.Errorf("file record creation time is in the future (created_at=%d, now=%d): %w", record.CreatedAt, now, ErrService)
	}
	if record.ConsumedAt != 0 {
		return ErrAlreadyDownloaded
	}
	if record.CreatedAt <= now-s.downloadFileTTLSeconds {
		return ErrFileExpired
	}
	return nil
}
