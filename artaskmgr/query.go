package artaskmgr

import (
	"fmt"
	"math"
	"strings"

	"gorm.io/gorm"
)

func filterIn[T any](db *gorm.DB, column string, values []T) *gorm.DB {
	if len(values) == 0 {
		return db
	}
	return db.Where(column+" IN ?", values)
}

func filterText(db *gorm.DB, column, value string) *gorm.DB {
	if value == "" {
		return db
	}
	escaped := strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(value)
	return db.Where(column+" LIKE ? ESCAPE '!'", "%"+escaped+"%")
}

func filterTime(db *gorm.DB, column string, from, to int64) (*gorm.DB, error) {
	if from != 0 && to != 0 && from > to {
		return nil, fmt.Errorf("%w，%s 起始时间 %d 晚于 %d", ErrInvalidArgument, column, from, to)
	}
	if column != "created_at" && (from != 0 || to != 0) {
		db = db.Where(column + " <> 0")
	}
	if from != 0 {
		db = db.Where(column+" >= ?", from)
	}
	if to != 0 {
		db = db.Where(column+" <= ?", to)
	}
	return db, nil
}

func filterDates(db *gorm.DB, start, end string) (*gorm.DB, error) {
	if start != "" {
		if _, err := parseDate(start); err != nil {
			return nil, err
		}
		db = db.Where("task_date >= ?", start)
	}
	if end != "" {
		if _, err := parseDate(end); err != nil {
			return nil, err
		}
		db = db.Where("task_date <= ?", end)
	}
	if start != "" && end != "" && start > end {
		return nil, fmt.Errorf("%w，起始日期 %s 晚于 %s", ErrInvalidArgument, start, end)
	}
	return db, nil
}

func (m *Manager) filterTaskName(db *gorm.DB, name string) (*gorm.DB, bool) {
	if name == "" {
		return db, true
	}
	var ids []int64
	for id, task := range m.registered {
		if strings.Contains(task.Name, name) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return db, false
	}
	return db.Where("task_id IN ?", ids), true
}

type pagination struct {
	offset int
	limit  int
}

// 在名称筛选前统一校验，避免无匹配的空结果掩盖非法分页。
func normalizePage(page, size int) (pagination, error) {
	if page == 0 {
		page = 1
	}
	if size == 0 {
		size = 10
	}
	if page < 1 || size < 1 || page-1 > math.MaxInt/size {
		return pagination{}, fmt.Errorf("%w，页码=%d，每页=%d", ErrInvalidArgument, page, size)
	}
	return pagination{offset: (page - 1) * size, limit: size}, nil
}

func pageRows[T any](query *gorm.DB, order string, page pagination) ([]T, int64, error) {
	var total int64
	if err := query.Session(&gorm.Session{}).Count(&total).Error; err != nil {
		return nil, 0, databaseError("统计 "+query.Statement.Table, err)
	}
	rows := make([]T, 0)
	if int64(page.offset) >= total {
		return rows, total, nil
	}
	if err := query.Order(order).Offset(page.offset).Limit(page.limit).Find(&rows).Error; err != nil {
		return nil, 0, databaseError("分页查询 "+query.Statement.Table, err)
	}
	return rows, total, nil
}

// GetTaskConfigList 查询当前配置，返回原始依赖和注册名称，按任务 ID 升序。
func (m *Manager) GetTaskConfigList(q TaskConfigQuery) ([]TaskConfigInfo, int64, error) {
	page, err := normalizePage(q.Page, q.PageSize)
	if err != nil {
		return nil, 0, err
	}
	db, matched := m.filterTaskName(m.repo.db.Table(m.repo.configs), q.TaskName)
	if !matched {
		return []TaskConfigInfo{}, 0, nil
	}
	db = filterIn(db, "task_id", q.TaskIDs)
	db = filterIn(db, "group_id", q.GroupIDs)
	db = filterText(db, "dependencies", q.Dependencies)
	if q.Enabled != nil {
		db = db.Where("enabled = ?", *q.Enabled)
	}
	if q.AutoCreate != nil {
		db = db.Where("auto_create = ?", *q.AutoCreate)
	}
	rows, total, err := pageRows[configRow](db, "task_id ASC", page)
	if err != nil {
		return nil, 0, err
	}
	list := make([]TaskConfigInfo, 0, len(rows))
	for _, row := range rows {
		input, err := row.decode()
		if err != nil {
			return nil, 0, err
		}
		list = append(list, TaskConfigInfo{
			TaskConfig: input.Config, TaskName: m.registered[row.TaskID].Name, Dependencies: input.Dependencies,
		})
	}
	return list, total, nil
}

// GetTaskDependencies 查询当前生效的前置任务，recursive 决定是否沿前置路径递归。
func (m *Manager) GetTaskDependencies(taskID int64, recursive bool) ([]int64, error) {
	s, err := m.repo.loadSnapshot(nil)
	if err != nil {
		return nil, err
	}
	return s.relations(taskID, recursive, false)
}

// GetTaskDependents 查询当前依赖该任务的任务 ID，按升序去重。
func (m *Manager) GetTaskDependents(taskID int64, recursive bool) ([]int64, error) {
	s, err := m.repo.loadSnapshot(nil)
	if err != nil {
		return nil, err
	}
	return s.relations(taskID, recursive, true)
}

// GetBatchList 按创建时间等条件查询批次，按记录主键降序。
func (m *Manager) GetBatchList(q BatchQuery) ([]Batch, int64, error) {
	page, err := normalizePage(q.Page, q.PageSize)
	if err != nil {
		return nil, 0, err
	}
	db := m.repo.db.Table(m.repo.batches)
	db = filterIn(db, "batch_id", q.BatchIDs)
	db = filterIn(db, "creator_id", q.CreatorIDs)
	db = filterIn(db, "priority", q.Priorities)
	db = filterIn(db, "mode", q.Modes)
	db = filterIn(db, "status", q.Statuses)
	db = filterText(db, "name", q.Name)
	db, err = filterTime(db, "created_at", q.StartTime, q.EndTime)
	if err != nil {
		return nil, 0, err
	}
	rows, total, err := pageRows[batchRow](db, "id DESC", page)
	if err != nil {
		return nil, 0, err
	}
	list := make([]Batch, len(rows))
	for i, row := range rows {
		list[i] = Batch(row)
	}
	return list, total, nil
}

// GetBatchTaskList 按记录主键降序查询任务，实际时间范围排除尚未发生的零值。
func (m *Manager) GetBatchTaskList(q BatchTaskQuery) ([]BatchTaskInfo, int64, error) {
	page, err := normalizePage(q.Page, q.PageSize)
	if err != nil {
		return nil, 0, err
	}
	db, err := filterDates(m.repo.db.Table(m.repo.tasks), q.StartDate, q.EndDate)
	if err != nil {
		return nil, 0, err
	}
	db, err = filterTime(db, "started_at", q.StartedAtFrom, q.StartedAtTo)
	if err != nil {
		return nil, 0, err
	}
	db, err = filterTime(db, "finished_at", q.FinishedAtFrom, q.FinishedAtTo)
	if err != nil {
		return nil, 0, err
	}
	db, matched := m.filterTaskName(db, q.TaskName)
	if !matched {
		return []BatchTaskInfo{}, 0, nil
	}
	db = filterIn(db, "id", q.IDs)
	db = filterIn(db, "batch_id", q.BatchIDs)
	db = filterIn(db, "task_id", q.TaskIDs)
	db = filterIn(db, "run_instance_id", q.RunInstanceIDs)
	db = filterIn(db, "priority", q.Priorities)
	db = filterIn(db, "status", q.Statuses)
	rows, total, err := pageRows[taskRow](db, "id DESC", page)
	if err != nil {
		return nil, 0, err
	}
	list := make([]BatchTaskInfo, 0, len(rows))
	for _, row := range rows {
		task, err := row.task()
		if err != nil {
			return nil, 0, err
		}
		list = append(list, BatchTaskInfo{BatchTask: task, TaskName: m.registered[row.TaskID].Name})
	}
	return list, total, nil
}
