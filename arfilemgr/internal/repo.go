package internal

import (
	"gorm.io/gorm"
)

type FileRepo struct {
	db *gorm.DB
}

// ConsumeDownloadFile atomically grants a single download, including across processes.
func (repo *FileRepo) ConsumeDownloadFile(fileCode string, userId uint64, timestamp int64, timestampLimit int64) (bool, error) {
	result := repo.db.Model(&DownloadFileList{}).
		Where("file_code = ? AND user_id = ? AND consumed_at = 0 AND created_at > ? AND created_at <= ?", fileCode, userId, timestampLimit, timestamp).
		Update("consumed_at", timestamp)
	return result.RowsAffected == 1, result.Error
}

func (repo *FileRepo) SaveDownloadInfo(record *DownloadFileList) error {
	return repo.db.Create(record).Error
}

func (repo *FileRepo) GetDownloadFileInfoByCode(fileCode string) (*DownloadFileList, error) {
	var record DownloadFileList
	if err := repo.db.Where("file_code = ?", fileCode).Take(&record).Error; err != nil {
		return nil, err
	}
	return &record, nil
}

func NewFileRepo(db *gorm.DB) *FileRepo {
	return &FileRepo{
		db: db,
	}
}

func (repo *FileRepo) SaveUploadInfo(record *UploadFileList) error {
	return repo.db.Create(record).Error
}

func (repo *FileRepo) GetUploadFileInfoByCode(fileCode string) (*UploadFileList, error) {
	var record UploadFileList
	if err := repo.db.Where("file_code = ?", fileCode).Take(&record).Error; err != nil {
		return nil, err
	}
	return &record, nil
}
