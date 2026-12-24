package artaskmgr

import (
	"fmt"

	"gorm.io/gorm"
)

type repository struct {
	db      *gorm.DB
	configs string
	batches string
	tasks   string
}

func newRepository(db *gorm.DB, prefix string) repository {
	return repository{
		db:      db.Session(&gorm.Session{NewDB: true}),
		configs: prefix + "task_config",
		batches: prefix + "batch",
		tasks:   prefix + "batch_task",
	}
}

// DDL 对应 schema.sql，表名只由已验证的前缀构造。
func (r repository) migrate() error {
	tables := []struct {
		name  string
		model any
	}{
		{r.configs, &configRow{}},
		{r.batches, &batchRow{}},
		{r.tasks, &taskRow{}},
	}
	for _, table := range tables {
		db := r.db.Table(table.name).Set("gorm:table_options", "ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_general_ci")
		if err := db.AutoMigrate(table.model); err != nil {
			return databaseError("迁移表 "+table.name, err)
		}
	}
	return nil
}

// 用整数读取布尔列，以便发现库中不合法的状态值。
type configRow struct {
	TaskID       int64  `gorm:"column:task_id;primaryKey;autoIncrement:false;not null"`
	GroupID      int64  `gorm:"column:group_id;not null;default:0"`
	Enabled      int8   `gorm:"column:enabled;not null;default:0"`
	AutoCreate   int8   `gorm:"column:auto_create;not null;default:0"`
	StartMinute  int    `gorm:"column:start_minute;size:32;not null;default:0"`
	Sort         int    `gorm:"column:sort;size:32;not null;default:10"`
	InstanceIDs  string `gorm:"column:instance_ids;type:text;not null"`
	Dependencies string `gorm:"column:dependencies;type:text;not null"`
}

type batchRow struct {
	ID           uint64      `gorm:"column:id;primaryKey;autoIncrement;not null"`
	BatchID      string      `gorm:"column:batch_id;size:64;not null;uniqueIndex:uk_batch_id"`
	Name         string      `gorm:"column:name;size:255;not null"`
	CreatorID    int64       `gorm:"column:creator_id;not null;default:0"`
	CreatorName  string      `gorm:"column:creator_name;size:100;not null;default:''"`
	Priority     int         `gorm:"column:priority;size:32;not null"`
	Mode         BatchMode   `gorm:"column:mode;size:8;not null"`
	Status       BatchStatus `gorm:"column:status;size:8;not null;default:0"`
	TaskCount    int         `gorm:"column:task_count;size:32;not null"`
	SuccessCount int         `gorm:"column:success_count;size:32;not null;default:0"`
	CreatedAt    int64       `gorm:"column:created_at;autoCreateTime:false;not null;index:idx_created_at"`
	StartedAt    int64       `gorm:"column:started_at;not null;default:0"`
	FinishedAt   int64       `gorm:"column:finished_at;not null;default:0"`
}

type taskRow struct {
	ID            uint64     `gorm:"column:id;primaryKey;autoIncrement;not null;index:idx_schedule,priority:6"`
	BatchID       string     `gorm:"column:batch_id;size:64;not null;index:idx_batch_status,priority:1"`
	TaskID        int64      `gorm:"column:task_id;not null;index:idx_schedule,priority:5;index:idx_dependency,priority:1"`
	TaskDate      string     `gorm:"column:task_date;type:char(10);not null;index:idx_schedule,priority:3;index:idx_dependency,priority:2;index:idx_task_date"`
	Priority      int        `gorm:"column:priority;size:32;not null;index:idx_schedule,priority:2"`
	Sort          int        `gorm:"column:sort;size:32;not null;default:10;index:idx_schedule,priority:4"`
	ExecutableAt  int64      `gorm:"column:executable_at;not null"`
	InstanceIDs   string     `gorm:"column:instance_ids;type:text;not null"`
	RunInstanceID int        `gorm:"column:run_instance_id;size:32;not null;default:0;index:idx_instance_status,priority:1"`
	StartedAt     int64      `gorm:"column:started_at;not null;default:0"`
	FinishedAt    int64      `gorm:"column:finished_at;not null;default:0"`
	Status        TaskStatus `gorm:"column:status;size:8;not null;default:0;index:idx_schedule,priority:1;index:idx_dependency,priority:3;index:idx_batch_status,priority:2;index:idx_instance_status,priority:2"`
	Detail        string     `gorm:"column:detail;type:text;not null"`
}

func (row taskRow) task() (BatchTask, error) {
	ids, err := parseInstanceIDs(row.InstanceIDs)
	if err != nil {
		return BatchTask{}, fmt.Errorf("%w，记录 ID=%d，实例列表: %w", ErrInvalidTaskConfig, row.ID, err)
	}
	return BatchTask{
		ID: row.ID, BatchID: row.BatchID, TaskID: row.TaskID, TaskDate: row.TaskDate,
		Priority: row.Priority, Sort: row.Sort, ExecutableAt: row.ExecutableAt,
		InstanceIDs: ids, RunInstanceID: row.RunInstanceID, StartedAt: row.StartedAt,
		FinishedAt: row.FinishedAt, Status: row.Status, Detail: row.Detail,
	}, nil
}
