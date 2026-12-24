package artaskmgr

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

const maxTextBytes = 65535

func encodeInstanceIDs(ids []int) (string, error) {
	if len(ids) == 0 {
		return "", fmt.Errorf("实例列表为空")
	}
	var result strings.Builder
	for i, id := range ids {
		if id <= 0 || id > math.MaxInt32 {
			return "", fmt.Errorf("实例 ID=%d 超出正整数 INT 范围", id)
		}
		if i > 0 {
			result.WriteByte(',')
		}
		result.WriteString(strconv.Itoa(id))
	}
	if result.Len() > maxTextBytes {
		return "", fmt.Errorf("实例列表超过 TEXT 容量")
	}
	return result.String(), nil
}

func parseInstanceIDs(encoded string) ([]int, error) {
	parts := strings.Split(encoded, ",")
	ids := make([]int, len(parts))
	for i, part := range parts {
		id, err := strconv.ParseUint(part, 10, 31)
		if err != nil {
			return nil, fmt.Errorf("实例 ID=%q: %w", part, err)
		}
		if id == 0 {
			return nil, fmt.Errorf("实例 ID 不能为 0")
		}
		ids[i] = int(id)
	}
	return ids, nil
}

func encodeDependencies(deps []TaskDependency) (string, error) {
	var result strings.Builder
	for i, dep := range deps {
		if dep.TaskID <= 0 || dep.DiffDay < 0 {
			return "", fmt.Errorf("前置任务 ID=%d，日期偏移=%d", dep.TaskID, dep.DiffDay)
		}
		if i > 0 {
			result.WriteByte(',')
		}
		result.WriteString(strconv.FormatInt(dep.TaskID, 10))
		result.WriteByte('-')
		result.WriteString(strconv.Itoa(dep.DiffDay))
	}
	if result.Len() > maxTextBytes {
		return "", fmt.Errorf("依赖声明超过 TEXT 容量")
	}
	return result.String(), nil
}

func parseDependencies(encoded string) ([]TaskDependency, error) {
	if encoded == "" {
		return []TaskDependency{}, nil
	}
	parts := strings.Split(encoded, ",")
	deps := make([]TaskDependency, len(parts))
	for i, part := range parts {
		task, days, ok := strings.Cut(part, "-")
		if !ok {
			return nil, fmt.Errorf("依赖 %q 缺少日期偏移", part)
		}
		id, err := strconv.ParseUint(task, 10, 63)
		if err != nil {
			return nil, fmt.Errorf("依赖 %q: %w", part, err)
		}
		if id == 0 {
			return nil, fmt.Errorf("依赖 %q 的任务 ID 不能为 0", part)
		}
		diff, err := strconv.ParseUint(days, 10, strconv.IntSize-1)
		if err != nil {
			return nil, fmt.Errorf("依赖 %q: %w", part, err)
		}
		deps[i] = TaskDependency{TaskID: int64(id), DiffDay: int(diff)}
	}
	return deps, nil
}

// 日期本身不带时区，只有构造可执行时刻时才套用本次业务时区。
func parseDate(date string) (time.Time, error) {
	day, err := time.Parse(time.DateOnly, date)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w，业务日期=%q: %w", ErrInvalidArgument, date, err)
	}
	return day, nil
}

func executableAt(day time.Time, minute int, loc *time.Location) int64 {
	year, month, date := day.Date()
	return time.Date(year, month, date, minute/60, minute%60, 0, 0, loc).Unix()
}
