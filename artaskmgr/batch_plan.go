package artaskmgr

import (
	"fmt"
	"math"
	"sort"
	"time"
	"unicode/utf8"
)

// 普通建批在锁外固定计划。重建在锁内生成，提交不明时保留该次计划用于核对。
type batchPlan struct {
	batch batchRow
	tasks []taskRow
}

func (p *batchPlan) add(c TaskConfig, day time.Time, loc *time.Location, ids string) {
	p.tasks = append(p.tasks, taskRow{
		BatchID: p.batch.BatchID, TaskID: c.TaskID, TaskDate: day.Format(time.DateOnly),
		Priority: p.batch.Priority, Sort: c.Sort, ExecutableAt: executableAt(day, c.StartMinute, loc),
		InstanceIDs: ids,
	})
	p.batch.TaskCount = len(p.tasks)
}

func dailyPlans(s *snapshot, date string, now time.Time, newID func() string) ([]batchPlan, error) {
	day, err := parseDate(date)
	if err != nil {
		return nil, err
	}
	var selected []TaskConfig
	for _, input := range s.configs {
		c := input.Config
		if c.Enabled && c.AutoCreate {
			selected = append(selected, c)
		}
	}
	sort.Slice(selected, func(i, j int) bool {
		if selected[i].GroupID != selected[j].GroupID {
			return selected[i].GroupID < selected[j].GroupID
		}
		return selected[i].TaskID < selected[j].TaskID
	})
	plans := make([]batchPlan, 0)
	for i, c := range selected {
		if i == 0 || c.GroupID != selected[i-1].GroupID {
			id := newID()
			plans = append(plans, batchPlan{batch: batchRow{
				BatchID: id, Name: "自动批次_" + id, Priority: 1, Mode: BatchModeContinue, CreatedAt: now.Unix(),
			}})
		}
		ids, err := encodeInstanceIDs(c.InstanceIDs)
		if err != nil {
			return nil, fmt.Errorf("%w，任务 ID=%d: %w", ErrInvalidTaskConfig, c.TaskID, err)
		}
		plans[len(plans)-1].add(c, day, now.Location(), ids)
	}
	return plans, nil
}

func validateBatchNames(name, creator string) error {
	if !utf8.ValidString(name) || utf8.RuneCountInString(name) > 255 ||
		!utf8.ValidString(creator) || utf8.RuneCountInString(creator) > 100 {
		return fmt.Errorf("%w，批次名称或创建人名称格式或长度无效", ErrInvalidArgument)
	}
	return nil
}

func validateManual(input CreateBatchInput) (batchRow, string, error) {
	if len(input.Tasks) == 0 {
		return batchRow{}, "", fmt.Errorf("%w，手动批次任务为空", ErrInvalidArgument)
	}
	if err := validateBatchNames(input.Name, input.CreatorName); err != nil {
		return batchRow{}, "", err
	}
	if input.Priority == 0 {
		input.Priority = 3
	}
	if input.Priority < 1 || input.Priority > math.MaxInt32 {
		return batchRow{}, "", fmt.Errorf("%w，优先级=%d", ErrInvalidArgument, input.Priority)
	}
	if input.Mode == 0 {
		input.Mode = BatchModeInterrupt
	}
	if input.Mode != BatchModeInterrupt && input.Mode != BatchModeContinue {
		return batchRow{}, "", fmt.Errorf("%w，批次模式=%d", ErrInvalidArgument, input.Mode)
	}
	ids, err := encodeInstanceIDs(input.InstanceIDs)
	if err != nil {
		return batchRow{}, "", fmt.Errorf("%w，手动批次: %w", ErrInvalidArgument, err)
	}
	return batchRow{
		Name: input.Name, CreatorID: input.CreatorID, CreatorName: input.CreatorName,
		Priority: input.Priority, Mode: input.Mode,
	}, ids, nil
}

func manualPlan(s *snapshot, input CreateBatchInput, now time.Time, newID func() string) (batchPlan, error) {
	batch, ids, err := validateManual(input)
	if err != nil {
		return batchPlan{}, err
	}
	batch.CreatedAt = now.Unix()
	batch.BatchID = newID()
	if batch.Name == "" {
		batch.Name = "手动批次_" + batch.BatchID
	}
	plan := batchPlan{batch: batch}
	requested := make(map[int]bool, len(input.InstanceIDs))
	for _, id := range input.InstanceIDs {
		requested[id] = true
	}
	seen := make(map[taskKey]struct{})
	for _, item := range input.Tasks {
		c := s.configs[item.TaskID].Config
		if !c.Enabled {
			return batchPlan{}, fmt.Errorf("%w，任务 ID=%d", ErrTaskConfigNotFound, item.TaskID)
		}
		if !intersects(c.InstanceIDs, requested) {
			return batchPlan{}, fmt.Errorf("%w，任务 ID=%d，配置实例=%v，指定实例=%v", ErrNoMatchingInstance, item.TaskID, c.InstanceIDs, input.InstanceIDs)
		}
		start, err := parseDate(item.StartDate)
		if err != nil {
			return batchPlan{}, fmt.Errorf("任务 ID=%d，起始日期: %w", item.TaskID, err)
		}
		end, err := parseDate(item.EndDate)
		if err != nil {
			return batchPlan{}, fmt.Errorf("任务 ID=%d，结束日期: %w", item.TaskID, err)
		}
		if start.After(end) {
			return batchPlan{}, fmt.Errorf("%w，任务 ID=%d，起始日期 %s 晚于 %s", ErrInvalidArgument, item.TaskID, item.StartDate, item.EndDate)
		}
		for day := start; !day.After(end); day = day.AddDate(0, 0, 1) {
			key := taskKey{item.TaskID, day.Format(time.DateOnly)}
			if _, found := seen[key]; found {
				return batchPlan{}, fmt.Errorf("%w，任务 ID=%d，日期=%s", ErrDuplicateBatchTask, key.taskID, key.date)
			}
			seen[key] = struct{}{}
			plan.add(c, day, now.Location(), ids)
		}
	}
	return plan, nil
}

func intersects(ids []int, requested map[int]bool) bool {
	for _, id := range ids {
		if requested[id] {
			return true
		}
	}
	return false
}
