package artaskmgr

import (
	"fmt"

	"gorm.io/gorm"
)

// AddTaskConfig 原子新增一批配置。已禁用的任务 ID 也视为已存在。
func (m *Manager) AddTaskConfig(inputs ...TaskConfigInput) error {
	return m.changeConfigs(inputs, false)
}

// SaveTaskConfig 完整覆盖一批已有配置，空依赖清除原声明。写入后由项目调用 Refresh。
func (m *Manager) SaveTaskConfig(inputs ...TaskConfigInput) error {
	return m.changeConfigs(inputs, true)
}

func (m *Manager) changeConfigs(inputs []TaskConfigInput, replace bool) error {
	if len(inputs) == 0 {
		return fmt.Errorf("%w，至少需要一项任务配置", ErrInvalidArgument)
	}
	changes := make([]configRow, len(inputs))
	seen := make(map[int64]struct{}, len(inputs))
	for i, input := range inputs {
		id := input.Config.TaskID
		if _, found := seen[id]; found {
			return fmt.Errorf("%w，任务 ID=%d", ErrDuplicateTaskID, id)
		}
		seen[id] = struct{}{}
		row, err := encodeConfig(input)
		if err != nil {
			return err
		}
		changes[i] = row
	}

	op := fmt.Sprintf("写入任务配置，实例 ID=%d", m.instanceID)
	return m.retryTableWrite(m.repo.configLock(), op, false, func(tx *gorm.DB, _ writeMode) error {
		current, err := m.repo.loadConfigs(tx)
		if err != nil {
			return err
		}
		merged, err := mergeConfigs(current, changes, replace)
		if err != nil {
			return err
		}
		if _, err := buildSnapshot(merged, m.registered); err != nil {
			return err
		}
		if !replace {
			if err := tx.Table(m.repo.configs).CreateInBatches(&changes, 100).Error; err != nil {
				return databaseError("新增任务配置", err)
			}
			return nil
		}
		// 显式选中全部非主键字段，保留 false、0 和空串。相同内容更新可命中零行。
		for _, row := range changes {
			err := tx.Table(m.repo.configs).Where("task_id = ?", row.TaskID).
				Select("*").Omit("task_id").Updates(&row).Error
			if err != nil {
				return databaseError(fmt.Sprintf("覆盖任务配置，任务 ID=%d", row.TaskID), err)
			}
		}
		return nil
	})
}

// current 是在本次表锁内新读出的副本，可原地合并。整个输入合并完成后再做环检测。
func mergeConfigs(current, changes []configRow, replace bool) ([]configRow, error) {
	positions := make(map[int64]int, len(current))
	for i, row := range current {
		positions[row.TaskID] = i
	}
	for _, row := range changes {
		i, exists := positions[row.TaskID]
		if replace && !exists {
			return nil, fmt.Errorf("%w，任务 ID=%d", ErrTaskConfigNotFound, row.TaskID)
		}
		if !replace && exists {
			return nil, fmt.Errorf("%w，任务 ID=%d", ErrTaskConfigExists, row.TaskID)
		}
		if replace {
			current[i] = row
		} else {
			current = append(current, row)
		}
	}
	return current, nil
}
