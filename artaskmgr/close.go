package artaskmgr

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func validateBatchID(id string) error {
	if strings.TrimSpace(id) == "" || !utf8.ValidString(id) || utf8.RuneCountInString(id) > 64 {
		return fmt.Errorf("%w，原批次号为空或格式无效", ErrInvalidArgument)
	}
	return nil
}

// CloseBatch 先锁行。重建已持有整表写锁，直接读取当前记录。
func (r repository) managementBatch(db *gorm.DB, id string) (batchRow, error) {
	var batch batchRow
	// 缺失是预期的资格错误。用 Find 避免 GORM 把零行作为查询异常打印。
	result := db.Table(r.batches).Where("batch_id = ?", id).Limit(1).Find(&batch)
	if result.Error != nil {
		return batch, databaseError("读取原批次", result.Error)
	}
	if result.RowsAffected == 0 || batch.BatchID != id {
		return batch, ErrBatchNotFound
	}
	return batch, nil
}

func checkClosable(status BatchStatus) error {
	switch status {
	case BatchStatusRunning, BatchStatusFailed:
		return nil
	case BatchStatusWaiting:
		return ErrBatchNotStarted
	case BatchStatusFinished:
		return ErrBatchFinished
	case BatchStatusClosing:
		return ErrBatchClosing
	case BatchStatusClosed:
		return ErrBatchClosed
	default:
		return fmt.Errorf("%w，未知批次状态=%d", ErrTaskStateConflict, status)
	}
}

type closeResult struct {
	changed         int64
	running         int64
	status          BatchStatus
	confirmedByRead bool
}

// CloseBatch 放弃等待和失败任务。提交后立即返回，已抢占任务自行结算。
func (m *Manager) CloseBatch(batchID string) error {
	if err := validateBatchID(batchID); err != nil {
		return err
	}
	op := "主动关闭，原批次 ID=" + batchID
	var result closeResult
	var pendingCommit bool
	r := m.repo
	err := retryWrite(m.logger, op, true, func(mode writeMode) error {
		var now int64
		if mode != confirmOnly {
			now = m.now().Unix()
		}
		return r.transaction(func(tx *gorm.DB) error {
			batch, err := r.managementBatch(tx.Clauses(clause.Locking{Strength: "UPDATE"}), batchID)
			if err != nil {
				return err
			}
			if pendingCommit && (batch.Status == BatchStatusClosing || batch.Status == BatchStatusClosed) {
				// 无法判定提交者，丢弃前次尝试的影响行数。
				running, err := r.runningCount(tx, batchID)
				if err != nil {
					return err
				}
				result = closeResult{running: running, status: batch.Status, confirmedByRead: true}
				return errNoWrite
			}
			if err := checkClosable(batch.Status); err != nil {
				return err
			}
			if mode == confirmOnly {
				return errNotCommitted
			}
			// 锁内仍可关闭说明上次未提交。若本轮在提交前失败，不能再把外部关闭当作确认。
			result, err = r.closeBatch(tx, batch, now)
			pendingCommit = err == nil
			return err
		})
	})
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	changed := ""
	if !result.confirmedByRead {
		changed = fmt.Sprintf("，关闭任务数=%d", result.changed)
	}
	m.logger.Info(fmt.Sprintf("主动关闭成功，原批次 ID=%s%s，剩余执行中=%d，批次状态=%d", batchID, changed, result.running, result.status))
	return nil
}

func (r repository) runningCount(tx *gorm.DB, id string) (int64, error) {
	var n int64
	if err := tx.Table(r.tasks).Where("batch_id = ? AND status = ?", id, TaskStatusRunning).Count(&n).Error; err != nil {
		return 0, databaseError("统计执行中任务", err)
	}
	return n, nil
}

// 调用者已锁定并校验原批次。只改任务状态，保留失败详情和执行信息。
func (r repository) closeBatch(tx *gorm.DB, batch batchRow, now int64) (closeResult, error) {
	var result closeResult
	update := tx.Table(r.tasks).Where("batch_id = ? AND status IN ?", batch.BatchID,
		[]TaskStatus{TaskStatusWaiting, TaskStatusFailed}).Update("status", TaskStatusClosed)
	if update.Error != nil {
		return result, databaseError("关闭等待和失败任务", update.Error)
	}
	result.changed = update.RowsAffected
	n, err := r.runningCount(tx, batch.BatchID)
	if err != nil {
		return result, err
	}
	result.running = n
	result.status = BatchStatusClosing
	changes := make(map[string]any)
	if n == 0 {
		result.status = BatchStatusClosed
		end, err := r.finishTime(tx, batch, now)
		if err != nil {
			return result, err
		}
		changes["finished_at"] = end
	}
	changes["status"] = result.status
	update = tx.Table(r.batches).Where("id = ? AND status = ?", batch.ID, batch.Status).Updates(changes)
	return result, checkTaskUpdate(update, "关闭批次", batch.ID)
}
