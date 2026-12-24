package artaskmgr

import (
	"fmt"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 抢占、结算、重启恢复均按批次行、任务行的次序加锁。
// 在两次锁定读之间不建立一致性读快照。
func (r repository) lockTarget(tx *gorm.DB, target taskRow) (batchRow, taskRow, error) {
	var batch batchRow
	var row taskRow
	lock := clause.Locking{Strength: "UPDATE"}
	if err := tx.Table(r.batches).Clauses(lock).Where("batch_id = ?", target.BatchID).Take(&batch).Error; err != nil {
		return batch, row, databaseError("锁定批次 "+target.BatchID, err)
	}
	if err := tx.Table(r.tasks).Clauses(lock).Where("id = ?", target.ID).Take(&row).Error; err != nil {
		return batch, row, databaseError(fmt.Sprintf("锁定记录 %d", target.ID), err)
	}
	if row.BatchID != target.BatchID || row.TaskID != target.TaskID || row.TaskDate != target.TaskDate || batch.BatchID != row.BatchID {
		return batch, row, fmt.Errorf("%w，记录 ID=%d 的批次或任务标识已变更", ErrTaskStateConflict, target.ID)
	}
	return batch, row, nil
}

func checkTaskUpdate(result *gorm.DB, operation string, id uint64) error {
	if result.Error != nil {
		return databaseError(fmt.Sprintf("%s，记录 ID=%d", operation, id), result.Error)
	}
	if result.RowsAffected != 1 {
		return fmt.Errorf("%w，%s，记录 ID=%d，更新条数=%d", ErrTaskStateConflict, operation, id, result.RowsAffected)
	}
	return nil
}
