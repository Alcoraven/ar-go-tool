package artaskmgr

import (
	"database/sql"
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
	var closed *batchRow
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
			// 失败结果提交后可能被关闭或重建。状态变化不能代替对原结果的逐项核对。
			matches := row.Status == result.status || result.status == TaskStatusFailed && row.Status == TaskStatusClosed
			if mode != writeInitial && matches && row.FinishedAt == result.finishedAt && row.Detail == result.detail {
				return errNoWrite
			}
			if row.Status != TaskStatusRunning {
				return fmt.Errorf("%w，当前状态=%d", ErrTaskStateConflict, row.Status)
			}
			if mode == confirmOnly {
				return errNotCommitted
			}
			if batch.Status != BatchStatusRunning && batch.Status != BatchStatusClosing {
				return fmt.Errorf("%w，结算时批次状态=%d", ErrTaskStateConflict, batch.Status)
			}
			closed, err = m.repo.applyResult(tx, batch, row, result, settledAt)
			return err
		})
	})
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	m.logClosed(closed)
	return nil
}

func (r repository) applyResult(tx *gorm.DB, batch batchRow, row taskRow, result taskResult, settledAt int64) (*batchRow, error) {
	if batch.Status == BatchStatusClosing && result.status == TaskStatusFailed {
		result.status = TaskStatusClosed
	}
	update := tx.Table(r.tasks).
		Where("id = ? AND status = ? AND run_instance_id = ?", row.ID, TaskStatusRunning, row.RunInstanceID).
		Updates(map[string]any{"status": result.status, "finished_at": result.finishedAt, "detail": result.detail})
	if err := checkTaskUpdate(update, "保存任务结果", row.ID); err != nil {
		return nil, err
	}

	if result.status == TaskStatusFailed && batch.Mode == BatchModeInterrupt {
		err := tx.Table(r.tasks).Where("batch_id = ? AND status = ?", row.BatchID, TaskStatusWaiting).
			Update("status", TaskStatusClosed).Error
		if err != nil {
			return nil, databaseError("关闭同批等待任务", err)
		}
	}

	return r.advanceBatch(tx, batch, result.status == TaskStatusSuccess, settledAt)
}

// 同批次的结算和遗留占用清理都已锁住批次行。返回值只用于提交确认后的关闭日志。
func (r repository) advanceBatch(tx *gorm.DB, batch batchRow, success bool, now int64) (*batchRow, error) {
	statuses := []TaskStatus{TaskStatusRunning}
	if batch.Status != BatchStatusClosing {
		statuses = append(statuses, TaskStatusWaiting)
	}
	pending, err := exists(tx.Table(r.tasks).Where("batch_id = ? AND status IN ?", batch.BatchID, statuses))
	if err != nil {
		return nil, databaseError("检查批次是否结束", err)
	}
	changes := make(map[string]any)
	if success {
		batch.SuccessCount++
		changes["success_count"] = batch.SuccessCount
	}
	var closed *batchRow
	if !pending {
		end, err := r.finishTime(tx, batch, now)
		if err != nil {
			return nil, err
		}
		switch {
		case batch.Status == BatchStatusClosing:
			changes["status"] = BatchStatusClosed
			closed = &batch
		case batch.SuccessCount == batch.TaskCount:
			changes["status"] = BatchStatusFinished
		default:
			changes["status"] = BatchStatusFailed
		}
		changes["finished_at"] = end
	}
	if len(changes) == 0 {
		return nil, nil
	}
	update := tx.Table(r.batches).Where("id = ? AND status = ?", batch.ID, batch.Status).Updates(changes)
	return closed, checkTaskUpdate(update, "结算批次", batch.ID)
}

// 锁外采样可能早于先提交的另一项结果。已关闭的失败记录也有真实结束时间。
func (r repository) finishTime(tx *gorm.DB, batch batchRow, now int64) (int64, error) {
	if batch.Status == BatchStatusFailed {
		return batch.FinishedAt, nil
	}
	var latest sql.NullInt64
	err := tx.Table(r.tasks).Select("MAX(finished_at)").
		Where("batch_id = ? AND finished_at <> 0", batch.BatchID).Row().Scan(&latest)
	if err != nil {
		return 0, databaseError("读取批次最晚任务结束时间", err)
	}
	if latest.Valid && latest.Int64 > now {
		now = latest.Int64
	}
	if batch.StartedAt > now {
		now = batch.StartedAt
	}
	return now, nil
}

func (m *Manager) logClosed(batch *batchRow) {
	if batch != nil {
		m.logger.Info(fmt.Sprintf("批次关闭完成，批次 ID=%s，成功数量=%d，任务总数=%d", batch.BatchID, batch.SuccessCount, batch.TaskCount))
	}
}
