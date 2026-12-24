package artaskmgr

import "fmt"

const (
	scheduleColumns = "id, batch_id, task_id, task_date, status, executable_at, instance_ids, run_instance_id"
	scheduleOrder   = "priority ASC, task_date ASC, sort ASC, task_id ASC, id ASC"
)

type scheduleRound struct {
	rows     []taskRow
	blocking map[taskKey]struct{}
}

func blockingStatuses() []TaskStatus {
	return []TaskStatus{TaskStatusWaiting, TaskStatusRunning, TaskStatusFailed}
}

// 固定投影按列顺序扫描，复用接收变量，避免逐行反射和分配完整任务对象。
func (r repository) scheduleRows(buffer []taskRow) ([]taskRow, error) {
	rows, err := r.db.Table(r.tasks).Select(scheduleColumns).
		Where("status IN ?", blockingStatuses()).Order(scheduleOrder).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	buffer = buffer[:0]
	var row taskRow
	for rows.Next() {
		err := rows.Scan(&row.ID, &row.BatchID, &row.TaskID, &row.TaskDate, &row.Status,
			&row.ExecutableAt, &row.InstanceIDs, &row.RunInstanceID)
		if err != nil {
			return nil, err
		}
		buffer = append(buffer, row)
	}
	return buffer, rows.Err()
}

// 在一次 Run 内复用容量，每轮用数据库的新结果重建列表和阻塞集合。
func (m *Manager) readRound(round *scheduleRound) error {
	rows, err := m.repo.scheduleRows(round.rows)
	if err != nil {
		return databaseError(fmt.Sprintf("实例 ID=%d，读取调度记录", m.instanceID), err)
	}
	round.rows = rows
	if round.blocking == nil {
		round.blocking = make(map[taskKey]struct{}, len(round.rows))
	}
	for key := range round.blocking {
		delete(round.blocking, key)
	}
	for i := range round.rows {
		row := &round.rows[i]
		if row.Status == TaskStatusRunning && row.RunInstanceID == m.instanceID {
			return fmt.Errorf("%w，%s", ErrTaskStateConflict, m.taskContext(*row))
		}
		round.blocking[taskKey{row.TaskID, row.TaskDate}] = struct{}{}
	}
	return nil
}

func containsInstance(ids []int, id int) bool {
	for _, allowed := range ids {
		if id == allowed {
			return true
		}
	}
	return false
}

// 通过初筛时一并返回配对的直接依赖键，抢占事务复用它们。
func (m *Manager) candidate(round *scheduleRound, row taskRow, now int64) ([]taskKey, bool, error) {
	c := m.snapshot.configs[row.TaskID].Config
	if row.Status != TaskStatusWaiting || !c.Enabled || row.ExecutableAt > now || !containsInstance(c.InstanceIDs, m.instanceID) {
		return nil, false, nil
	}
	ids, err := parseInstanceIDs(row.InstanceIDs)
	if err != nil {
		return nil, false, fmt.Errorf("%w，%s，实例列表: %w", ErrInvalidTaskConfig, m.taskContext(row), err)
	}
	if !containsInstance(ids, m.instanceID) {
		return nil, false, nil
	}
	keys, err := m.snapshot.dependencyKeys(row.TaskID, row.TaskDate)
	if err != nil {
		return nil, false, fmt.Errorf("%s: %w", m.taskContext(row), err)
	}
	for _, key := range keys {
		if _, blocked := round.blocking[key]; blocked {
			return nil, false, nil
		}
	}
	return keys, true, nil
}
