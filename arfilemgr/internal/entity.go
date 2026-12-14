package internal

type UploadFileList struct {
	Id             uint64 `gorm:"column:id;type:bigint unsigned;primaryKey;autoIncrement;"`
	FileCode       string `gorm:"column:file_code;type:varchar(50);unique;not null;"`
	CreatedAt      int64  `gorm:"column:created_at;type:bigint;autoCreateTime:false;"`
	UserId         uint64 `gorm:"column:user_id;type:bigint unsigned;"`
	SourceFileName string `gorm:"column:source_file_name;type:text;"`
	SavePath       string `gorm:"column:save_path;type:text;"`
}

func (UploadFileList) TableName() string { return "upload_file_list" }

type DownloadFileList struct {
	Id         uint64 `gorm:"column:id;type:bigint unsigned;primaryKey;autoIncrement;"`
	FileCode   string `gorm:"column:file_code;type:varchar(50);unique;not null;"`
	CreatedAt  int64  `gorm:"column:created_at;type:bigint;autoCreateTime:false;"`
	UserId     uint64 `gorm:"column:user_id;type:bigint unsigned;"`
	SavePath   string `gorm:"column:save_path;type:text;"`
	ConsumedAt int64  `gorm:"column:consumed_at;type:bigint;not null;default:0;"`
}

func (DownloadFileList) TableName() string { return "download_file_list" }
