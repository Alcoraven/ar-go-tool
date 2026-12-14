package arfilemgr

import "gorm.io/gorm"

const (
	defaultFileTTLSeconds int64 = 30 * 60
	maxFileTTLSeconds     int64 = 7 * 24 * 60 * 60
)

// Config specifies the database, table initialization and file-code validity periods.
// TTLs accept 0 to 604800 seconds (7 days). Zero selects 30 minutes. AutoMigrate defaults to false.
type Config struct {
	GormDB                 *gorm.DB
	AutoMigrate            bool
	UploadFileTTLSeconds   int64
	DownloadFileTTLSeconds int64
}

// Option configures a FileService. Later options override earlier ones.
type Option func(*Config)

// WithGormDB sets the required initialized GORM handle. The caller owns its lifetime.
// Transactions and DryRun are rejected. The service reuses the pool without
// inheriting the caller's query clauses or request context.
func WithGormDB(db *gorm.DB) Option {
	return func(config *Config) {
		config.GormDB = db
	}
}

// WithAutoMigrate enables or disables migration of the upload and download tables.
// Migration is disabled by default and may change existing table structures.
func WithAutoMigrate(enabled bool) Option {
	return func(config *Config) {
		config.AutoMigrate = enabled
	}
}

// WithUploadFileTTLSeconds sets the upload file-code validity period in seconds (1 to 604800, or 0 for the default).
func WithUploadFileTTLSeconds(seconds int64) Option {
	return func(config *Config) {
		config.UploadFileTTLSeconds = seconds
	}
}

// WithDownloadFileTTLSeconds sets the download file-code validity period in seconds (1 to 604800, or 0 for the default).
func WithDownloadFileTTLSeconds(seconds int64) Option {
	return func(config *Config) {
		config.DownloadFileTTLSeconds = seconds
	}
}
