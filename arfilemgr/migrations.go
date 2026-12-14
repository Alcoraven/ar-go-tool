package arfilemgr

import (
	"fmt"

	"github.com/alcoraven/ar-go-tool/arfilemgr/internal"

	"gorm.io/gorm"
)

// InitTables creates missing upload and download tables and migrates existing ones.
// Call it explicitly when table initialization is managed outside NewFileService.
func InitTables(db *gorm.DB) error {
	cleanDB, err := prepareGormDB(db)
	if err != nil {
		return err
	}
	return migrateTables(cleanDB)
}

func migrateTables(db *gorm.DB) error {
	if err := db.AutoMigrate(&internal.UploadFileList{}, &internal.DownloadFileList{}); err != nil {
		return fmt.Errorf("initialize file tables: %w: %w", ErrDatabase, err)
	}
	return nil
}
