package artaskmgr

// TaskHandler 接收原始业务日期 YYYY-MM-DD，业务依赖由闭包或方法值提供。
type TaskHandler func(date string) error

// Task 定义任务 ID、展示名称和执行方法。
type Task struct {
	ID      int64
	Name    string
	Handler TaskHandler
}

// Logger 由调用方实现，输出级别和格式由实现决定。
type Logger interface {
	Info(...any)
	Error(...any)
}

// TaskConfig 保存任务配置。Sort 为零时取 10，StartMinute 从业务日零点算起。
type TaskConfig struct {
	TaskID      int64
	GroupID     int64
	Enabled     bool
	AutoCreate  bool
	StartMinute int
	Sort        int
	InstanceIDs []int
}

// TaskDependency 指定直接前置任务，DiffDay 为向前回溯的自然日数。
type TaskDependency struct {
	TaskID  int64
	DiffDay int
}

// TaskConfigInput 是一次新增或完整覆盖的配置及原始依赖。
type TaskConfigInput struct {
	Config       TaskConfig
	Dependencies []TaskDependency
}

// TaskConfigInfo 包含注册名称和数据库中保存的原始依赖。
type TaskConfigInfo struct {
	TaskConfig
	TaskName     string
	Dependencies []TaskDependency
}

// TaskConfigQuery 按当前配置筛选，布尔指针为 nil 表示不限。
type TaskConfigQuery struct {
	TaskIDs      []int64
	TaskName     string
	GroupIDs     []int64
	Dependencies string
	Enabled      *bool
	AutoCreate   *bool
	Page         int
	PageSize     int
}

// BatchMode 控制任务失败后同批等待记录的处理方式。
type BatchMode int

// BatchStatus 表示批次的执行进度。
type BatchStatus int

// TaskStatus 表示单条任务记录的执行状态。
type TaskStatus int

// CreateTaskInput 指定手动补算的任务和闭区间业务日期。
type CreateTaskInput struct {
	TaskID    int64
	StartDate string
	EndDate   string
}

// CreateBatchInput 指定一次手动建批的全部记录及共同的实例范围。
type CreateBatchInput struct {
	Name        string
	CreatorID   int64
	CreatorName string
	Priority    int
	Mode        BatchMode
	InstanceIDs []int
	Tasks       []CreateTaskInput
}

// RebuildBatchInput 指定原批次和新批次的创建信息。Name 为空时自动命名。
type RebuildBatchInput struct {
	BatchID     string
	Name        string
	CreatorID   int64
	CreatorName string
}

// Batch 为一次创建产生的批次，时间字段以 Unix 秒表示。
type Batch struct {
	ID           uint64
	BatchID      string
	Name         string
	CreatorID    int64
	CreatorName  string
	Priority     int
	Mode         BatchMode
	Status       BatchStatus
	TaskCount    int
	SuccessCount int
	CreatedAt    int64
	StartedAt    int64
	FinishedAt   int64
}

// BatchTask 为可独立抢占的一条任务记录，时间字段以 Unix 秒表示。
type BatchTask struct {
	ID            uint64
	BatchID       string
	TaskID        int64
	TaskDate      string
	Priority      int
	Sort          int
	ExecutableAt  int64
	InstanceIDs   []int
	RunInstanceID int
	StartedAt     int64
	FinishedAt    int64
	Status        TaskStatus
	Detail        string
}

// BatchTaskInfo 在记录上补充当前注册的任务名称。
type BatchTaskInfo struct {
	BatchTask
	TaskName string
}

// BatchQuery 筛选批次，StartTime 和 EndTime 按创建时间过滤。
type BatchQuery struct {
	BatchIDs   []string
	Name       string
	CreatorIDs []int64
	Priorities []int
	Modes      []BatchMode
	Statuses   []BatchStatus
	StartTime  int64
	EndTime    int64
	Page       int
	PageSize   int
}

// BatchTaskQuery 筛选批次任务，RunInstanceIDs 仅匹配实际执行者。
type BatchTaskQuery struct {
	IDs            []uint64
	BatchIDs       []string
	TaskIDs        []int64
	TaskName       string
	StartDate      string
	EndDate        string
	RunInstanceIDs []int
	Priorities     []int
	Statuses       []TaskStatus
	StartedAtFrom  int64
	StartedAtTo    int64
	FinishedAtFrom int64
	FinishedAtTo   int64
	Page           int
	PageSize       int
}

const (
	BatchModeInterrupt BatchMode = 1 // 报错中断，关闭同批等待记录。
	BatchModeContinue  BatchMode = 2 // 报错继续，保留同批等待记录。
)

const (
	BatchStatusWaiting BatchStatus = iota
	BatchStatusRunning
	BatchStatusFinished // 正常结束，全部成功。
	BatchStatusFailed   // 异常结束，无等待、执行中任务且未全部成功。
	BatchStatusClosing  // 已停止新抢占，仍有任务执行中。
	BatchStatusClosed   // 主动关闭完成，或已重建的原批次。
)

const (
	TaskStatusWaiting TaskStatus = iota
	TaskStatusRunning
	TaskStatusSuccess
	TaskStatusFailed
	TaskStatusClosed
)
