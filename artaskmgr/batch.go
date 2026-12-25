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

const (
	taskInsertSize = 200
	batchPageSize  = 500
)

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
	tasks := func() *gorm.DB {
		return tx.Table(r.tasks).Where("batch_id IN ?", ids)
	}
	var count int64
	if err := tasks().Count(&count).Error; err != nil {
		return false, databaseError("统计待核对的建批任务", err)
	}
	if len(batches) == 0 && count == 0 {
		return false, nil
	}
	if len(batches) != len(plans) {
		return false, fmt.Errorf("%w，原批次仅匹配 %d/%d 组", ErrDatabase, len(batches), len(plans))
	}

	expectedBatches := make(map[string]batchRow, len(plans))
	var total int
	for _, plan := range plans {
		expectedBatches[plan.batch.BatchID] = plan.batch
		total += len(plan.tasks)
	}
	for _, batch := range batches {
		if expected, ok := expectedBatches[batch.BatchID]; !ok || expected != batch {
			return false, fmt.Errorf("%w，批次 %s 的创建信息不符", ErrDatabase, batch.BatchID)
		}
		delete(expectedBatches, batch.BatchID)
	}
	if count != int64(total) {
		return false, fmt.Errorf("%w，建批任务共 %d 条，预期 %d 条", ErrDatabase, count, total)
	}

	// 索引指向原计划，不再复制整批任务。不同组的任务键分别核对。
	expectedTasks := make(map[string]map[taskKey]*taskRow, len(plans))
	for _, plan := range plans {
		group := make(map[taskKey]*taskRow, len(plan.tasks))
		for i := range plan.tasks {
			row := &plan.tasks[i]
			group[taskKey{row.TaskID, row.TaskDate}] = row
		}
		expectedTasks[plan.batch.BatchID] = group
	}

	// FindInBatches 以自增主键升序翻页。只清除比较副本的主键，保留页末游标。
	var page []taskRow
	query := tasks().Select("id, batch_id, task_id, task_date, priority, sort, executable_at, instance_ids")
	result := query.Limit(total).FindInBatches(&page, batchPageSize, func(_ *gorm.DB, _ int) error {
		for _, row := range page {
			group := expectedTasks[row.BatchID]
			key := taskKey{row.TaskID, row.TaskDate}
			row.ID = 0
			if expected := group[key]; expected == nil || *expected != row {
				return fmt.Errorf("批次 %s 任务 ID=%d 日期=%s 重复或创建信息不符", row.BatchID, row.TaskID, row.TaskDate)
			}
			delete(group, key)
			if len(group) == 0 {
				delete(expectedTasks, row.BatchID)
			}
		}
		return nil
	})
	if result.Error != nil {
		return false, databaseError("核对建批任务", result.Error)
	}
	if result.RowsAffected != count || len(expectedTasks) != 0 {
		return false, fmt.Errorf("%w，建批任务未完整匹配，已读取 %d/%d 条", ErrDatabase, result.RowsAffected, count)
	}
	return true, nil
}
