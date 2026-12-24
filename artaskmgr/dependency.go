package artaskmgr

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

type taskKey struct {
	taskID int64
	date   string
}

// configs 保存完整声明。两张邻接表只包含两端均已启用的边。
type snapshot struct {
	configs      map[int64]TaskConfigInput
	dependencies map[int64][]TaskDependency
	dependents   map[int64][]TaskDependency
}

func validateConfig(c TaskConfig) error {
	switch {
	case c.TaskID <= 0:
		return fmt.Errorf("%w，任务 ID=%d", ErrInvalidTaskConfig, c.TaskID)
	case c.StartMinute < 0 || c.StartMinute >= 24*60:
		return fmt.Errorf("%w，任务 ID=%d，执行分钟=%d", ErrInvalidTaskConfig, c.TaskID, c.StartMinute)
	case c.Sort <= 0 || c.Sort > math.MaxInt32:
		return fmt.Errorf("%w，任务 ID=%d，排序=%d", ErrInvalidTaskConfig, c.TaskID, c.Sort)
	}
	return nil
}

func encodeConfig(input TaskConfigInput) (configRow, error) {
	c := input.Config
	if c.Sort == 0 {
		c.Sort = 10
	}
	if err := validateConfig(c); err != nil {
		return configRow{}, err
	}
	ids, err := encodeInstanceIDs(c.InstanceIDs)
	if err != nil {
		return configRow{}, fmt.Errorf("%w，任务 ID=%d: %w", ErrInvalidTaskConfig, c.TaskID, err)
	}
	deps, err := encodeDependencies(input.Dependencies)
	if err != nil {
		return configRow{}, fmt.Errorf("%w，任务 ID=%d: %w", ErrInvalidTaskConfig, c.TaskID, err)
	}
	row := configRow{
		TaskID: c.TaskID, GroupID: c.GroupID, StartMinute: c.StartMinute, Sort: c.Sort,
		InstanceIDs: ids, Dependencies: deps,
	}
	if c.Enabled {
		row.Enabled = 1
	}
	if c.AutoCreate {
		row.AutoCreate = 1
	}
	return row, nil
}

func (row configRow) decode() (TaskConfigInput, error) {
	if row.Enabled < 0 || row.Enabled > 1 || row.AutoCreate < 0 || row.AutoCreate > 1 {
		return TaskConfigInput{}, fmt.Errorf("%w，任务 ID=%d，启用=%d，自动创建=%d", ErrInvalidTaskConfig, row.TaskID, row.Enabled, row.AutoCreate)
	}
	c := TaskConfig{
		TaskID: row.TaskID, GroupID: row.GroupID, Enabled: row.Enabled == 1, AutoCreate: row.AutoCreate == 1,
		StartMinute: row.StartMinute, Sort: row.Sort,
	}
	if err := validateConfig(c); err != nil {
		return TaskConfigInput{}, err
	}
	ids, err := parseInstanceIDs(row.InstanceIDs)
	if err != nil {
		return TaskConfigInput{}, fmt.Errorf("%w，任务 ID=%d: %w", ErrInvalidTaskConfig, c.TaskID, err)
	}
	deps, err := parseDependencies(row.Dependencies)
	if err != nil {
		return TaskConfigInput{}, fmt.Errorf("%w，任务 ID=%d: %w", ErrInvalidTaskConfig, c.TaskID, err)
	}
	c.InstanceIDs = ids
	return TaskConfigInput{Config: c, Dependencies: deps}, nil
}

func buildSnapshot(rows []configRow, registered registry) (*snapshot, error) {
	s := &snapshot{
		configs:      make(map[int64]TaskConfigInput, len(rows)),
		dependencies: make(map[int64][]TaskDependency),
		dependents:   make(map[int64][]TaskDependency),
	}
	for _, row := range rows {
		input, err := row.decode()
		if err != nil {
			return nil, err
		}
		if input.Config.Enabled && registered != nil {
			if _, ok := registered[row.TaskID]; !ok {
				return nil, fmt.Errorf("%w，任务 ID=%d", ErrTaskNotRegistered, row.TaskID)
			}
		}
		s.configs[row.TaskID] = input
	}
	for id, input := range s.configs {
		if !input.Config.Enabled {
			continue
		}
		for _, dep := range input.Dependencies {
			if !s.configs[dep.TaskID].Config.Enabled {
				continue
			}
			s.dependencies[id] = append(s.dependencies[id], dep)
			reverse := TaskDependency{TaskID: id, DiffDay: dep.DiffDay}
			s.dependents[dep.TaskID] = append(s.dependents[dep.TaskID], reverse)
		}
	}
	if err := s.checkCycles(rows); err != nil {
		return nil, err
	}
	return s, nil
}

// 只沿同日边做 DFS。正偏移会严格回到更早的日期。
func (s *snapshot) checkCycles(rows []configRow) error {
	done := make(map[int64]bool, len(rows))
	active := make(map[int64]int)
	var path []int64
	var visit func(int64) error
	visit = func(id int64) error {
		if done[id] {
			return nil
		}
		if start, found := active[id]; found {
			cycle := make([]string, 0, len(path)-start+1)
			for _, node := range path[start:] {
				cycle = append(cycle, strconv.FormatInt(node, 10))
			}
			cycle = append(cycle, strconv.FormatInt(id, 10))
			return fmt.Errorf("%w，%s", ErrCircularDependency, strings.Join(cycle, " -> "))
		}
		active[id] = len(path)
		path = append(path, id)
		for _, dep := range s.dependencies[id] {
			if dep.DiffDay == 0 {
				if err := visit(dep.TaskID); err != nil {
					return err
				}
			}
		}
		delete(active, id)
		path = path[:len(path)-1]
		done[id] = true
		return nil
	}
	for _, row := range rows {
		if err := visit(row.TaskID); err != nil {
			return err
		}
	}
	return nil
}

func (s *snapshot) relations(id int64, recursive, reverse bool) ([]int64, error) {
	if !s.configs[id].Config.Enabled {
		return nil, fmt.Errorf("%w，任务 ID=%d", ErrTaskConfigNotFound, id)
	}
	edges := s.dependencies
	if reverse {
		edges = s.dependents
	}
	// 起点已访问，但只有沿真实的边回到它时才出现在结果中。
	visited := map[int64]bool{id: true}
	result := make(map[int64]struct{})
	queue := []int64{id}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		for _, edge := range edges[current] {
			result[edge.TaskID] = struct{}{}
			if recursive && !visited[edge.TaskID] {
				visited[edge.TaskID] = true
				queue = append(queue, edge.TaskID)
			}
		}
	}
	ids := make([]int64, 0, len(result))
	for related := range result {
		ids = append(ids, related)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids, nil
}

// 调度只为直接声明计算日期键。业务日期以日历日回溯，跨月和闰日也适用。
func (s *snapshot) dependencyKeys(id int64, date string) ([]taskKey, error) {
	deps := s.dependencies[id]
	if len(deps) == 0 {
		return nil, nil
	}
	day, err := parseDate(date)
	if err != nil {
		return nil, err
	}
	keys := make([]taskKey, 0, len(deps))
	for _, dep := range deps {
		// 早于四位年份的日期没有可匹配记录，先避免超大偏移溢出。
		if dep.DiffDay > (day.Year()+1)*366 {
			continue
		}
		target := day.AddDate(0, 0, -dep.DiffDay)
		if target.Year() >= 0 {
			keys = append(keys, taskKey{dep.TaskID, target.Format(time.DateOnly)})
		}
	}
	return keys, nil
}
