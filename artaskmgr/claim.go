package artaskmgr

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"gorm.io/gorm"
)

type claimResult uint8

const (
	claimLost    claimResult = iota // 目标已被处理，继续原列表。
	claimBlocked                    // 依赖变化，必须重新全量读取。
	claimAcquired
)

func exists(query *gorm.DB) (bool, error) {
	var one int
	err := query.Select("1").Limit(1).Row().Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// 首次普通读取必须在目标加锁后。每个 ID 只匹配这一项声明对应的日期。
func (r repository) blocked(tx *gorm.DB, keys []taskKey) (bool, error) {
	if len(keys) == 0 {
		return false, nil
	}
	conditions := make([]string, len(keys))
	args := make([]any, 0, 2*len(keys))
	for i, key := range keys {
		conditions[i] = "(task_id = ? AND task_date = ?)"
		args = append(args, key.taskID, key.date)
	}
	query := tx.Table(r.tasks).Where("status IN ?", blockingStatuses()).
		Where("("+strings.Join(conditions, " OR ")+")", args...)
	found, err := exists(query)
	if err != nil {
		return false, databaseError("复查任务依赖", err)
	}
	return found, nil
}

func (m *Manager) claim(target taskRow, keys []taskKey) (taskRow, claimResult, error) {
	var claimed taskRow
	var outcome claimResult
	r := m.repo
	op := "抢占任务，" + m.taskContext(target)
	err := retryWrite(m.logger, op, true, func(mode writeMode) error {
		outcome = claimLost
		// 项目时钟可能使用同一连接池。只在取得独占连接前为本次写入取时。
		// 提交核对仍使用 claimed 中的原时间，最后一次只读核对无需取时。
		var startedAt int64
		if mode != confirmOnly {
			startedAt = m.now().Unix()
		}
		return r.transaction(func(tx *gorm.DB) error {
			batch, row, err := r.lockTarget(tx, target)
			if err != nil {
				return err
			}
			if row.Status != TaskStatusWaiting {
				// 只有本次调用刚尝试提交且尚未交给 Handler 的占用可以认领。
				if mode != writeInitial && row.Status == TaskStatusRunning && row.RunInstanceID == m.instanceID &&
					row.ID == claimed.ID && row.StartedAt == claimed.StartedAt {
					outcome = claimAcquired
					claimed = row
				}
				return errNoWrite
			}
			if batch.Status != BatchStatusWaiting && batch.Status != BatchStatusRunning {
				return errNoWrite
			}
			if mode == confirmOnly {
				return errNotCommitted
			}
			blocked, err := r.blocked(tx, keys)
			if err != nil {
				return err
			}
			if blocked {
				outcome = claimBlocked
				return errNoWrite
			}
			row.Status = TaskStatusRunning
			row.RunInstanceID = m.instanceID
			row.StartedAt = startedAt
			// 等待连接或行锁期间，其他实例可能已用更晚的时间启动批次。
			if batch.Status == BatchStatusRunning && row.StartedAt < batch.StartedAt {
				row.StartedAt = batch.StartedAt
			}
			update := tx.Table(r.tasks).Where("id = ? AND status = ?", row.ID, TaskStatusWaiting).
				Updates(map[string]any{"status": row.Status, "run_instance_id": row.RunInstanceID, "started_at": row.StartedAt})
			if err := checkTaskUpdate(update, "抢占", row.ID); err != nil {
				return err
			}
			if batch.Status == BatchStatusWaiting {
				update = tx.Table(r.batches).Where("id = ? AND status = ?", batch.ID, BatchStatusWaiting).
					Updates(map[string]any{"status": BatchStatusRunning, "started_at": row.StartedAt})
				if err := checkTaskUpdate(update, "启动批次", batch.ID); err != nil {
					return err
				}
			}
			claimed = row
			outcome = claimAcquired
			return nil
		})
	})
	if err != nil {
		return taskRow{}, claimLost, fmt.Errorf("%s: %w", op, err)
	}
	if outcome != claimAcquired {
		return taskRow{}, outcome, nil
	}
	return claimed, outcome, nil
}
