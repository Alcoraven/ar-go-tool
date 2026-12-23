// Package arbatchinsert groups concurrent submissions by batch and table for bulk GORM inserts.
package arbatchinsert

import (
	"bytes"
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
)

// Config 的数值字段取零时使用默认配置。
type Config struct {
	Workers        int           // 同时执行的 INSERT 上限，默认 4。
	BatchSize      int           // 单次 INSERT 最多写入的行数，默认 500。
	MaxPendingRows int           // 所有批次共用的行数上限，含复制、排队和写入中的行，默认 20000。
	FlushInterval  time.Duration // 未满批数据的合并窗口，默认 200ms。
	WriteTimeout   time.Duration // 单条 SQL 的超时，默认由数据库驱动控制。
	ReportInterval time.Duration // 进度通知间隔，默认 10s。

	// OnProgress 在每个批次内串行调用，跨批次可能并发。回调中请勿等待本批次 Finish。
	OnProgress func(Report)
	// ZeroValues 按表配置缺失列的零值，例如 {"logs": {"count": 0, "name": ""}}。
	// 显式传入的 nil 会保留。未配置的列遵循 GORM 的批量插入规则。
	ZeroValues map[string]map[string]interface{}
}

// New 创建可长期复用的写入器。数据库连接池由调用方管理。
func New(db *gorm.DB, config Config) (*Inserter, error) {
	if db == nil || db.Config == nil || db.Statement == nil || db.Dialector == nil ||
		db.ConnPool == nil || db.Statement.ConnPool == nil || db.DryRun {
		return nil, errors.New("arbatchinsert: expected an initialized GORM database")
	}
	if db.Error != nil {
		return nil, db.Error
	}
	_, configTx := db.ConnPool.(gorm.TxCommitter)
	_, statementTx := db.Statement.ConnPool.(gorm.TxCommitter)
	if configTx || statementTx {
		return nil, errors.New("arbatchinsert: cannot share a transaction across inserts")
	}
	if config.Workers < 0 || config.BatchSize < 0 || config.MaxPendingRows < 0 ||
		config.FlushInterval < 0 || config.WriteTimeout < 0 || config.ReportInterval < 0 {
		return nil, errors.New("arbatchinsert: negative configuration value")
	}
	if config.Workers == 0 {
		config.Workers = 4
	}
	if config.BatchSize == 0 {
		config.BatchSize = 500
	}
	if config.MaxPendingRows == 0 {
		config.MaxPendingRows = 20000
	}
	if config.FlushInterval == 0 {
		config.FlushInterval = 200 * time.Millisecond
	}
	if config.ReportInterval == 0 {
		config.ReportInterval = 10 * time.Second
	}
	if config.ZeroValues != nil {
		defaults := make(map[string]map[string]interface{}, len(config.ZeroValues))
		for name, values := range config.ZeroValues {
			defaults[name] = copyRecord(values, nil)
		}
		config.ZeroValues = defaults
	}

	return &Inserter{
		db:     db.Session(&gorm.Session{NewDB: true, Context: context.Background()}),
		config: config,
	}, nil
}

// GORM 可能回写自增主键，文件读取器也可能复用字节缓冲区。
func copyRecord(record, defaults map[string]interface{}) map[string]interface{} {
	row := make(map[string]interface{}, len(record))
	for key, value := range record {
		if data, ok := value.([]byte); ok {
			value = bytes.Clone(data)
		}
		row[key] = value
	}
	for key, value := range defaults {
		if _, exists := row[key]; !exists {
			row[key] = value
		}
	}
	return row
}
