package artaskmgr

import (
	"fmt"

	"gorm.io/gorm"
)

// 只取未成功记录的不可变字段。以原主键分页，不把旧主键带入新计划。
func (r repository) rebuildTasks(tx *gorm.DB, batchID string) ([]taskRow, error) {
	query := func() *gorm.DB {
		return tx.Table(r.tasks).Where("batch_id = ? AND status IN ?", batchID,
			[]TaskStatus{TaskStatusWaiting, TaskStatusFailed, TaskStatusClosed})
	}
	var count int64
	if err := query().Count(&count).Error; err != nil {
		return nil, databaseError("统计待重建任务", err)
	}
	if count == 0 {
		return nil, fmt.Errorf("%w，原批次没有待重建任务", ErrTaskStateConflict)
	}
	rows := make([]taskRow, 0, count)
	var last uint64
	for int64(len(rows)) < count {
		var page []taskRow
		err := query().Select("id, task_id, task_date, priority, sort, executable_at, instance_ids").
			Where("id > ?", last).Order("id ASC").Limit(batchPageSize).Find(&page).Error
		if err != nil {
			return nil, databaseError("读取待重建任务", err)
		}
		if len(page) == 0 || int64(len(rows)+len(page)) > count {
			return nil, fmt.Errorf("%w，待重建任务数量不符", ErrDatabase)
		}
		last = page[len(page)-1].ID
		rows = append(rows, page...)
	}
	return rows, nil
}

// 只按待重建的 ID 读取必要字段。无需解析分组、执行分钟或依赖图。
func (r repository) rebuildConfigs(tx *gorm.DB, rows []taskRow) (map[int64]configRow, error) {
	ids := make([]int64, 0)
	seen := make(map[int64]bool)
	for _, row := range rows {
		if !seen[row.TaskID] {
			seen[row.TaskID] = true
			ids = append(ids, row.TaskID)
		}
	}
	configs := make(map[int64]configRow, len(ids))
	for len(ids) > 0 {
		n := len(ids)
		if n > batchPageSize {
			n = batchPageSize
		}
		var page []configRow
		err := tx.Table(r.configs).Select("task_id, enabled, instance_ids").Where("task_id IN ?", ids[:n]).Find(&page).Error
		if err != nil {
			return nil, databaseError("读取重建配置", err)
		}
		for _, c := range page {
			configs[c.TaskID] = c
		}
		ids = ids[n:]
	}
	return configs, nil
}

// 同一任务的不同日期可能指定不同实例。仅缓存配置允许的实例，逐条核对原记录。
func rebuildPlan(old, next batchRow, rows []taskRow, configs map[int64]configRow, registered registry) (batchPlan, error) {
	next.Priority, next.Mode, next.TaskCount = old.Priority, old.Mode, len(rows)
	plan := batchPlan{batch: next, tasks: make([]taskRow, 0, len(rows))}
	allowed := make(map[int64]map[int]bool)
	for _, row := range rows {
		id := row.TaskID
		if allowed[id] == nil {
			c := configs[id]
			if c.Enabled == 0 {
				return batchPlan{}, fmt.Errorf("%w，任务 ID=%d，日期=%s", ErrTaskConfigNotFound, id, row.TaskDate)
			}
			if c.Enabled != 1 {
				return batchPlan{}, fmt.Errorf("%w，任务 ID=%d，日期=%s，启用=%d", ErrInvalidTaskConfig, id, row.TaskDate, c.Enabled)
			}
			if _, ok := registered[id]; !ok {
				return batchPlan{}, fmt.Errorf("%w，任务 ID=%d，日期=%s", ErrTaskNotRegistered, id, row.TaskDate)
			}
			ids, err := parseInstanceIDs(c.InstanceIDs)
			if err != nil {
				return batchPlan{}, fmt.Errorf("%w，任务 ID=%d，日期=%s，配置实例: %w", ErrInvalidTaskConfig, id, row.TaskDate, err)
			}
			allowed[id] = make(map[int]bool, len(ids))
			for _, instance := range ids {
				allowed[id][instance] = true
			}
		}
		ids, err := parseInstanceIDs(row.InstanceIDs)
		if err != nil {
			return batchPlan{}, fmt.Errorf("%w，任务 ID=%d，日期=%s，原实例: %w", ErrInvalidTaskConfig, id, row.TaskDate, err)
		}
		if !intersects(ids, allowed[id]) {
			return batchPlan{}, fmt.Errorf("%w，任务 ID=%d，日期=%s，配置实例=%s，原实例=%s", ErrNoMatchingInstance, id, row.TaskDate, configs[id].InstanceIDs, row.InstanceIDs)
		}
		plan.tasks = append(plan.tasks, taskRow{
			BatchID: next.BatchID, TaskID: id, TaskDate: row.TaskDate, ExecutableAt: row.ExecutableAt,
			InstanceIDs: row.InstanceIDs, Sort: row.Sort, Priority: row.Priority,
		})
	}
	return plan, nil
}
