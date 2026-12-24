package artaskmgr

import (
	"fmt"

	"github.com/alcoraven/ar-go-tool/artracer"
	"gorm.io/gorm"
)

// CreateDailyBatch 按当前已启用且自动创建的任务分组，所有组一起提交。
// 由调用方安排每日触发时间并控制跨调用去重。
func (m *Manager) CreateDailyBatch(date string) ([]string, error) {
	current, err := m.repo.loadSnapshot(nil)
	if err != nil {
		return nil, err
	}
	plans, err := dailyPlans(current, date, m.now(), artracer.GetUniqueTraceId)
	if err != nil {
		return nil, err
	}
	return m.createPlans(plans)
}

// CreateBatch 创建一个手动批次，按闭区间展开任务并保留完整的请求实例范围。
func (m *Manager) CreateBatch(input CreateBatchInput) (string, error) {
	current, err := m.repo.loadSnapshot(nil)
	if err != nil {
		return "", err
	}
	plan, err := manualPlan(current, input, m.now(), artracer.GetUniqueTraceId)
	if err != nil {
		return "", err
	}
	ids, err := m.createPlans([]batchPlan{plan})
	if err != nil {
		return "", err
	}
	return ids[0], nil
}

func (m *Manager) createPlans(plans []batchPlan) ([]string, error) {
	ids := make([]string, len(plans))
	if len(plans) == 0 {
		return ids, nil
	}
	for i, plan := range plans {
		ids[i] = plan.batch.BatchID
	}
	op := fmt.Sprintf("建批，实例 ID=%d，批次 ID=%v", m.instanceID, ids)
	err := m.retryTableWrite(m.repo.batchLock(), op, true, func(tx *gorm.DB, mode writeMode) error {
		if mode != writeInitial {
			committed, err := m.repo.confirmPlans(tx, plans, ids)
			if err != nil {
				return err
			}
			if committed {
				return errNoWrite
			}
			if mode == confirmOnly {
				return errNotCommitted
			}
		}
		return m.repo.insertPlans(tx, plans)
	})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	return ids, nil
}

const taskInsertSize = 200

func (r repository) insertPlans(tx *gorm.DB, plans []batchPlan) error {
	for _, plan := range plans {
		// GORM 会回填自增主键。批次用值副本，任务复制切片，保留原计划供重试。
		if err := tx.Table(r.batches).Create(&plan.batch).Error; err != nil {
			return databaseError("插入批次 "+plan.batch.BatchID, err)
		}
		rows := append([]taskRow(nil), plan.tasks...)
		if err := tx.Table(r.tasks).CreateInBatches(&rows, taskInsertSize).Error; err != nil {
			return databaseError("插入批次任务 "+plan.batch.BatchID, err)
		}
	}
	return nil
}

// 仅在原调用丢失提交确认时执行。投影不可变列，允许其他实例已抢占或结算。
func (r repository) confirmPlans(tx *gorm.DB, plans []batchPlan, ids []string) (bool, error) {
	var batches []batchRow
	err := tx.Table(r.batches).
		Select("batch_id, name, creator_id, creator_name, priority, mode, task_count, created_at").
		Where("batch_id IN ?", ids).Find(&batches).Error
	if err != nil {
		return false, databaseError("核对建批信息", err)
	}
	var tasks []taskRow
	err = tx.Table(r.tasks).
		Select("batch_id, task_id, task_date, priority, sort, executable_at, instance_ids").
		Where("batch_id IN ?", ids).Find(&tasks).Error
	if err != nil {
		return false, databaseError("核对建批任务", err)
	}
	if len(batches) == 0 && len(tasks) == 0 {
		return false, nil
	}
	if len(batches) != len(plans) {
		return false, fmt.Errorf("%w，原批次仅匹配 %d/%d 组", ErrDatabase, len(batches), len(plans))
	}

	expectedBatches := make(map[string]batchRow, len(plans))
	expectedTasks := make(map[taskRow]struct{}, len(tasks))
	for _, plan := range plans {
		expectedBatches[plan.batch.BatchID] = plan.batch
		for _, row := range plan.tasks {
			expectedTasks[row] = struct{}{}
		}
	}
	for _, batch := range batches {
		if expectedBatches[batch.BatchID] != batch {
			return false, fmt.Errorf("%w，批次 %s 的创建信息不符", ErrDatabase, batch.BatchID)
		}
	}
	for _, row := range tasks {
		if _, ok := expectedTasks[row]; !ok {
			return false, fmt.Errorf("%w，批次 %s 任务 ID=%d 日期=%s 重复或创建信息不符", ErrDatabase, row.BatchID, row.TaskID, row.TaskDate)
		}
		delete(expectedTasks, row)
	}
	if len(expectedTasks) > 0 {
		return false, fmt.Errorf("%w，原批次缺少 %d 条任务", ErrDatabase, len(expectedTasks))
	}
	return true, nil
}
