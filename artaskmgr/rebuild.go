package artaskmgr

import (
	"errors"
	"fmt"

	"github.com/alcoraven/ar-go-tool/artracer"
	"gorm.io/gorm"
)

// RebuildBatch 在同一事务中关闭原批次并创建一个只包含未成功记录的新批次。
// 已抢占的下游不受影响。若需持续阻塞下游，不要事先调用 CloseBatch。
func (m *Manager) RebuildBatch(input RebuildBatchInput) (string, error) {
	if err := validateBatchID(input.BatchID); err != nil {
		return "", err
	}
	if err := validateBatchNames(input.Name, input.CreatorName); err != nil {
		return "", fmt.Errorf("重建，原批次 ID=%s: %w", input.BatchID, err)
	}
	next := batchRow{
		BatchID: artracer.GetUniqueTraceId(), Name: input.Name, CreatedAt: m.now().Unix(),
		CreatorID: input.CreatorID, CreatorName: input.CreatorName,
	}
	if next.Name == "" {
		next.Name = "重建批次_" + next.BatchID
	}
	op := fmt.Sprintf("重建，原批次 ID=%s，新批次 ID=%s", input.BatchID, next.BatchID)
	r := m.repo
	var plan batchPlan
	err := m.retryTableWrite(r.rebuildLock(), op, true, func(tx *gorm.DB, mode writeMode) error {
		// 上次尝试的不可变内容优先，不能按现在的原批次或配置重算提交凭证。
		if mode != writeInitial {
			committed, err := r.confirmRebuild(tx, input.BatchID, plan)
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
		current, err := m.writeRebuild(tx, input.BatchID, next)
		if err != nil {
			return err
		}
		plan = current
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("%s: %w", op, err)
	}
	m.logger.Info(fmt.Sprintf("重建成功，原批次 ID=%s，新批次 ID=%s，重建任务数=%d，创建人 ID=%d，创建人=%s",
		input.BatchID, next.BatchID, plan.batch.TaskCount, next.CreatorID, next.CreatorName))
	return next.BatchID, nil
}

func (r repository) confirmRebuild(tx *gorm.DB, id string, plan batchPlan) (bool, error) {
	found, err := r.confirmPlans(tx, []batchPlan{plan}, []string{plan.batch.BatchID})
	if err != nil || !found {
		return false, err
	}
	old, err := r.managementBatch(tx, id)
	if errors.Is(err, ErrBatchNotFound) || err == nil && old.Status != BatchStatusClosed {
		return false, fmt.Errorf("%w，新批次已存在但原批次不存在或未关闭", ErrDatabase)
	}
	return err == nil, err
}

// 已持有三表锁。重试到这里时，原任务和配置都可能已变化。
func (m *Manager) writeRebuild(tx *gorm.DB, id string, next batchRow) (batchPlan, error) {
	r := m.repo
	old, err := r.managementBatch(tx, id)
	if err != nil {
		return batchPlan{}, err
	}
	if err := checkClosable(old.Status); err != nil {
		return batchPlan{}, err
	}
	running, err := exists(tx.Table(r.tasks).Where("batch_id = ? AND status = ?", old.BatchID, TaskStatusRunning))
	if err != nil {
		return batchPlan{}, databaseError("检查重建时的执行中任务", err)
	}
	if running {
		return batchPlan{}, ErrBatchHasRunningTasks
	}
	rows, err := r.rebuildTasks(tx, old.BatchID)
	if err != nil {
		return batchPlan{}, err
	}
	configs, err := r.rebuildConfigs(tx, rows)
	if err != nil {
		return batchPlan{}, err
	}
	current, err := rebuildPlan(old, next, rows, configs, m.registered)
	if err != nil {
		return batchPlan{}, err
	}
	if err := r.insertPlans(tx, []batchPlan{current}); err != nil {
		return batchPlan{}, err
	}
	result, err := r.closeBatch(tx, old, next.CreatedAt)
	if err != nil {
		return batchPlan{}, err
	}
	if result.status != BatchStatusClosed {
		return batchPlan{}, ErrBatchHasRunningTasks
	}
	return current, nil
}
