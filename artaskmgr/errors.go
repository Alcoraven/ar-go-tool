package artaskmgr

import (
	"errors"
	"fmt"
)

// 调用方用 errors.Is 判断类别，错误文本携带本次操作的上下文。
var (
	ErrInvalidArgument      = errors.New("无效参数")
	ErrInvalidTask          = errors.New("任务定义无效")
	ErrDuplicateTaskID      = errors.New("任务 ID 重复")
	ErrTaskNotRegistered    = errors.New("已启用任务未注册")
	ErrInvalidTaskConfig    = errors.New("任务配置无效")
	ErrCircularDependency   = errors.New("同日循环依赖")
	ErrDatabase             = errors.New("数据库操作失败")
	ErrTaskExecute          = errors.New("任务执行失败")
	ErrTaskPanic            = errors.New("任务执行 panic")
	ErrTaskStateConflict    = errors.New("任务状态冲突")
	ErrTaskConfigExists     = errors.New("任务配置已存在")
	ErrTaskConfigNotFound   = errors.New("任务配置不存在或已禁用")
	ErrTableLockTimeout     = fmt.Errorf("%w，申请表锁超时", ErrDatabase)
	ErrDuplicateBatchTask   = errors.New("批次内任务重复")
	ErrNoMatchingInstance   = errors.New("任务没有共同执行实例")
	ErrBatchNotFound        = errors.New("批次不存在")
	ErrBatchNotStarted      = errors.New("批次尚未启动")
	ErrBatchFinished        = errors.New("批次已正常结束")
	ErrBatchClosing         = errors.New("批次关闭中")
	ErrBatchClosed          = errors.New("批次已关闭")
	ErrBatchHasRunningTasks = errors.New("批次仍有执行中任务")
)

func databaseError(operation string, err error) error {
	return fmt.Errorf("%w，%s: %w", ErrDatabase, operation, err)
}
