package artaskmgr

import (
	"fmt"
	"sync"
	"time"

	"gorm.io/gorm"
)

// Manager 为一个独立调度实例。使用 New 构造，调用方负责实例 ID 唯一和触发时机。
type Manager struct {
	repo       repository
	instanceID int
	registered registry
	now        func() time.Time
	logger     Logger

	// 只有 Run 和 Refresh 使用运行快照，持有同一把锁。
	mu       sync.Mutex
	snapshot *snapshot
}

// New 加载全量配置，恢复本实例的遗留占用。重启复用 ID 前应确保原执行者已停止。
func New(db *gorm.DB, instanceID int, tasks []Task, opts ...Option) (*Manager, error) {
	if db == nil || db.Config == nil || db.Statement == nil || db.Statement.ConnPool == nil ||
		db.Dialector == nil || db.Dialector.Name() != "mysql" || db.DryRun {
		return nil, fmt.Errorf("%w，需要可用的 MySQL GORM 连接", ErrInvalidArgument)
	}
	if db.Error != nil {
		return nil, fmt.Errorf("%w，GORM 连接: %w", ErrInvalidArgument, db.Error)
	}
	if _, inTx := db.Statement.ConnPool.(gorm.TxCommitter); inTx {
		return nil, fmt.Errorf("%w，需要独立连接池，收到事务句柄", ErrInvalidArgument)
	}
	if pool, err := db.DB(); err != nil || pool == nil {
		return nil, fmt.Errorf("%w，无法取得数据库连接池", ErrInvalidArgument)
	}
	o, err := parseOptions(instanceID, opts)
	if err != nil {
		return nil, err
	}
	tasksByID, err := register(tasks)
	if err != nil {
		return nil, err
	}

	r := newRepository(db, o.prefix)
	if o.autoMigrate {
		if err := r.migrate(); err != nil {
			return nil, err
		}
	}
	current, err := r.loadSnapshot(tasksByID)
	if err != nil {
		return nil, err
	}
	m := &Manager{repo: r, instanceID: instanceID, registered: tasksByID, now: o.now, logger: o.logger, snapshot: current}
	if err := m.recoverRunning(); err != nil {
		return nil, err
	}
	m.logger.Info(fmt.Sprintf("调度实例初始化成功，实例 ID=%d，任务配置数=%d", instanceID, len(current.configs)))
	return m, nil
}

// Refresh 在实例空闲时加载并校验新配置。忙时直接返回 nil，加载失败保留旧快照。
func (m *Manager) Refresh() error {
	if !m.mu.TryLock() {
		return nil
	}
	defer m.mu.Unlock()
	current, err := m.repo.loadSnapshot(m.registered)
	if err != nil {
		return err
	}
	m.snapshot = current
	return nil
}

func (r repository) loadConfigs(db *gorm.DB) ([]configRow, error) {
	var rows []configRow
	if err := db.Table(r.configs).Order("task_id ASC").Find(&rows).Error; err != nil {
		return nil, databaseError("读取任务配置", err)
	}
	return rows, nil
}

func (r repository) loadSnapshot(registered registry) (*snapshot, error) {
	rows, err := r.loadConfigs(r.db)
	if err != nil {
		return nil, err
	}
	return buildSnapshot(rows, registered)
}

func (m *Manager) taskContext(row taskRow) string {
	return fmt.Sprintf("实例 ID=%d，记录 ID=%d，批次 ID=%s，任务 ID=%d，名称=%s，日期=%s",
		m.instanceID, row.ID, row.BatchID, row.TaskID, m.registered[row.TaskID].Name, row.TaskDate)
}

// recoverRunning 只由 New 调用，每条记录在独立短事务内复核归属。
func (m *Manager) recoverRunning() error {
	r := m.repo
	var rows []taskRow
	err := r.db.Table(r.tasks).Select("id, batch_id, task_id, task_date").
		Where("run_instance_id = ? AND status = ?", m.instanceID, TaskStatusRunning).
		Order("batch_id ASC, id ASC").Find(&rows).Error
	if err != nil {
		return databaseError(fmt.Sprintf("检查实例 %d 遗留占用", m.instanceID), err)
	}
	for _, target := range rows {
		var action string
		var closed *batchRow
		err := retryWrite(m.logger, "恢复占用，"+m.taskContext(target), true, func(mode writeMode) error {
			var now int64
			if mode != confirmOnly {
				now = m.now().Unix()
			}
			return r.transaction(func(tx *gorm.DB) error {
				batch, row, err := r.lockTarget(tx, target)
				if err != nil {
					return err
				}
				if row.Status != TaskStatusRunning || row.RunInstanceID != m.instanceID {
					return errNoWrite
				}
				if mode == confirmOnly {
					return errNotCommitted
				}
				var changes map[string]any
				switch batch.Status {
				case BatchStatusRunning:
					action = "已重置遗留占用，"
					changes = map[string]any{"status": TaskStatusWaiting, "run_instance_id": 0, "started_at": 0}
				case BatchStatusClosing:
					// 未知业务结果，保留原执行信息，不生成任务结束时间。
					action = "已关闭遗留占用，"
					changes = map[string]any{"status": TaskStatusClosed}
				default:
					return fmt.Errorf("%w，恢复时批次状态=%d", ErrTaskStateConflict, batch.Status)
				}
				result := tx.Table(r.tasks).
					Where("id = ? AND status = ? AND run_instance_id = ?", row.ID, TaskStatusRunning, m.instanceID).
					Updates(changes)
				if err := checkTaskUpdate(result, "恢复占用", row.ID); err != nil {
					return err
				}
				if batch.Status == BatchStatusClosing {
					closed, err = r.advanceBatch(tx, batch, false, now)
				}
				return err
			})
		})
		if err != nil {
			return fmt.Errorf("%s: %w", m.taskContext(target), err)
		}
		if action != "" {
			m.logger.Info(action + m.taskContext(target))
			m.logClosed(closed)
		}
	}
	return nil
}
