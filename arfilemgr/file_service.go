package arfilemgr

import (
	"context"
	"fmt"

	"github.com/alcoraven/ar-go-tool/arfilemgr/internal"
	"github.com/alcoraven/ar-go-tool/artracer"

	"gorm.io/gorm"
)

type fileRepo interface {
	SaveUploadInfo(record *internal.UploadFileList) error
	GetUploadFileInfoByCode(fileCode string) (*internal.UploadFileList, error)
	SaveDownloadInfo(record *internal.DownloadFileList) error
	GetDownloadFileInfoByCode(fileCode string) (*internal.DownloadFileList, error)
	ConsumeDownloadFile(fileCode string, userId uint64, timestamp int64, timestampLimit int64) (bool, error)
}

type FileService struct {
	fileRepo               fileRepo
	uploadFileTTLSeconds   int64
	downloadFileTTLSeconds int64
}

// NewFileService validates configuration and optionally migrates the file tables.
// WithGormDB is required. WithAutoMigrate(true) enables automatic migration.
// The caller owns the database connection.
func NewFileService(options ...Option) (*FileService, error) {
	config := Config{
		UploadFileTTLSeconds:   defaultFileTTLSeconds,
		DownloadFileTTLSeconds: defaultFileTTLSeconds,
	}
	for i, option := range options {
		if option == nil {
			return nil, fmt.Errorf("initialize file service: option at index %d is nil: %w: %w", i, ErrService, ErrInvalidConfig)
		}
		option(&config)
	}
	db, err := prepareGormDB(config.GormDB)
	if err != nil {
		return nil, err
	}
	if config.UploadFileTTLSeconds < 0 || config.UploadFileTTLSeconds > maxFileTTLSeconds {
		return nil, fmt.Errorf("initialize file service: UploadFileTTLSeconds must be between 0 and %d seconds: %w: %w", maxFileTTLSeconds, ErrService, ErrInvalidConfig)
	}
	if config.DownloadFileTTLSeconds < 0 || config.DownloadFileTTLSeconds > maxFileTTLSeconds {
		return nil, fmt.Errorf("initialize file service: DownloadFileTTLSeconds must be between 0 and %d seconds: %w: %w", maxFileTTLSeconds, ErrService, ErrInvalidConfig)
	}
	if config.UploadFileTTLSeconds == 0 {
		config.UploadFileTTLSeconds = defaultFileTTLSeconds
	}
	if config.DownloadFileTTLSeconds == 0 {
		config.DownloadFileTTLSeconds = defaultFileTTLSeconds
	}
	if config.AutoMigrate {
		if err := migrateTables(db); err != nil {
			return nil, err
		}
	}
	return &FileService{
		fileRepo:               internal.NewFileRepo(db),
		uploadFileTTLSeconds:   config.UploadFileTTLSeconds,
		downloadFileTTLSeconds: config.DownloadFileTTLSeconds,
	}, nil
}

// prepareGormDB validates the supplied handle without opening or pinging a connection.
// NewDB drops caller-specific clauses on each operation while reusing the connection pool.
func prepareGormDB(db *gorm.DB) (*gorm.DB, error) {
	if db == nil {
		return nil, fmt.Errorf("database is required: %w: %w", ErrService, ErrInvalidConfig)
	}
	if db.Error != nil {
		return nil, fmt.Errorf("GORM handle has an error: %w: %w: %w", ErrService, ErrInvalidConfig, db.Error)
	}
	if db.Config == nil || db.Statement == nil || db.Dialector == nil ||
		db.ConnPool == nil || db.Statement.ConnPool == nil {
		return nil, fmt.Errorf("incomplete GORM handle: %w: %w", ErrService, ErrInvalidConfig)
	}
	if db.DryRun {
		return nil, fmt.Errorf("GORM DryRun is not supported: %w: %w", ErrService, ErrInvalidConfig)
	}
	// Begin replaces Statement.ConnPool, while a transaction supplied directly
	// to the driver can also appear in Config.ConnPool.
	_, configTx := db.ConnPool.(gorm.TxCommitter)
	_, statementTx := db.Statement.ConnPool.(gorm.TxCommitter)
	if configTx || statementTx {
		return nil, fmt.Errorf("GORM transactions are not supported: %w: %w", ErrService, ErrInvalidConfig)
	}
	return db.Session(&gorm.Session{NewDB: true, Context: context.Background()}), nil
}

func generateFileCode() (string, error) {
	code := artracer.GetUniqueTraceId()
	if len(code) == 0 || len(code) > 50 {
		return "", fmt.Errorf("generated file code must contain between 1 and 50 bytes: %w: %w", ErrService, ErrInvalidFileCode)
	}
	return code, nil
}
