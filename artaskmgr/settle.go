package artaskmgr

import (
	"fmt"

	"gorm.io/gorm"
)

// 业务结果在 Handler 返回后固定。存储重试不得改变任务结束时间或重新执行业务。
type taskResult struct {
	status     TaskStatus
	finishedAt int64
	detail     string
}

func (m *Manager) settle(claimed taskRow, result taskResult) error {
	op := "保存任务结果，" + m.taskContext(claimed)
	err := retryWrite(m.logger, op, true, func(mode writeMode) error {
		// 业务结束时间已固定。结算可能因日志、锁等待或重试而延后，单独在事务外取时。
		var settledAt int64
		if mode != confirmOnly {
			settledAt = m.now().Unix()
		}
		return m.repo.transaction(func(tx *gorm.DB) error {
			batch, row, err := m.repo.lockTarget(tx, claimed)
			if err != nil {
				return err
			}
			if row.RunInstanceID != m.instanceID || row.StartedAt != claimed.StartedAt {
				return fmt.Errorf("%w，实际执行者=%d，开始时间=%d", ErrTaskStateConflict, row.RunInstanceID, row.StartedAt)
			}
			if mode != writeInitial && row.Status == result.status && row.FinishedAt == result.finishedAt && row.Detail == result.detail {
				return errNoWrite
			}
			if row.Status != TaskStatusRunning {
				return fmt.Errorf("%w，当前状态=%d", ErrTaskStateConflict, row.Status)
			}
			if mode == confirmOnly {
				return errNotCommitted
			}
			return m.repo.applyResult(tx, batch, row, result, settledAt)
		})
	})
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	return nil
}

func (r repository) applyResult(tx *gorm.DB, batch batchRow, row taskRow, result taskResult, settledAt int64) error {
	update := tx.Table(r.tasks).
		Where("id = ? AND status = ? AND run_instance_id = ?", row.ID, TaskStatusRunning, row.RunInstanceID).
		Updates(map[string]any{"status": result.status, "finished_at": result.finishedAt, "detail": result.detail})
	if err := checkTaskUpdate(update, "保存任务结果", row.ID); err != nil {
		return err
	}

	if result.status == TaskStatusFailed && batch.Mode == BatchModeInterrupt {
		err := tx.Table(r.tasks).Where("batch_id = ? AND status = ?", row.BatchID, TaskStatusWaiting).
			Update("status", TaskStatusClosed).Error
		if err != nil {
			return databaseError("关闭同批等待任务", err)
		}
	}

	// 批次行锁串行化同批结算，首次普通读在取得锁并保存本条结果后进行。
	pending, err := exists(tx.Table(r.tasks).Where("batch_id = ? AND status IN ?", row.BatchID,
		[]TaskStatus{TaskStatusWaiting, TaskStatusRunning}))
	if err != nil {
		return databaseError("检查批次是否结束", err)
	}
	changes := make(map[string]any)
	if result.status == TaskStatusSuccess {
		changes["success_count"] = gorm.Expr("success_count + 1")
	}
	if !pending {
		// 取时之后、获得批次锁之前，其他实例仍可能先提交更晚的任务结果。
		// 仅在批次结束时读取已完成任务的最晚时间，关闭项没有业务结束时间。
		var latest int64
		err := tx.Table(r.tasks).Select("MAX(finished_at)").
			Where("batch_id = ? AND status IN ?", row.BatchID, []TaskStatus{TaskStatusSuccess, TaskStatusFailed}).
			Row().Scan(&latest)
		if err != nil {
			return databaseError("读取批次最晚任务结束时间", err)
		}
		if latest > settledAt {
			settledAt = latest
		}
		changes["status"] = BatchStatusFinished
		changes["finished_at"] = settledAt
	}
	if len(changes) == 0 {
		return nil
	}
	update = tx.Table(r.batches).Where("id = ?", batch.ID).Updates(changes)
	return checkTaskUpdate(update, "结算批次", batch.ID)
}
