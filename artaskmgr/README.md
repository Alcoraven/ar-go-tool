# artaskmgr 每日任务调度

`artaskmgr`（下文简称 atm）通过 GORM 和 MySQL InnoDB 协调多个进程或协程。每个 `Manager` 串行执行任务，多个实例可竞争同一条任务记录。项目负责提供执行方法、创建批次、触发调度和处理异常。包内没有定时器。

## 接入前检查

| 业务方需要保障 | 设置与原因 |
| --- | --- |
| 调度数据库 | 使用同一主库的 GORM 连接池，向 `New` 传入 `*gorm.DB`，不要传入已开启的事务。调度读写均走主库，避免读到滞后状态。 |
| 事务隔离 | **所有物理连接统一使用 `REPEATABLE READ`**，包括新建和重连的连接。`READ UNCOMMITTED` 可能把尚未提交的前置任务成功状态当成事实，即使后来回滚，下游也可能已执行。 |
| 自动提交 | **连接交给 atm 时保持 `autocommit=1`**。关闭自动提交可能让普通查询留下未结束的事务，阻塞其他实例建批。atm 在显式锁表期间自行管理临时会话设置。 |
| 服务器和自定义时钟 | 保证服务器时间正确，各实例对业务时区的理解一致。任务初筛通过后若时钟回拨，仍可能执行。atm 不对回拨重新等待或补偿。 |
| 实际事件时间 | 业务方保证实际创建、开始及结束时的 Unix 秒不为 `0`。开始和结束时间用 `0` 表示尚未发生，查询这些时间范围时会排除零值。这个限制不禁止补算 `1970-01-01` 的历史任务。 |
| 调度实例 ID | 同一套调度表中，每个活跃实例使用唯一的正整数 ID。进程和协程都要区分。重启前先确认旧执行者已停止，再用原 ID 调用 `New`。 |
| 业务可重算 | 任务可能在业务写入后、调度结果保存前中断。项目需保证重算安全，例如按业务日期覆盖写入，给回调等外部副作用做好去重。 |

在 MySQL 5.6 中，可用下列语句抽查当前会话。预期结果为 `REPEATABLE-READ`、`1` 和 `1`。

```sql
SELECT @@SESSION.tx_isolation, @@SESSION.autocommit, @@SESSION.innodb_table_locks;
```

单次查询只能说明这一条连接的状态。应在建池和新连接配置中统一保障上述条件。atm 不会在初始化时逐条检查连接池，也不会替业务方修正不合规的默认设置。

## 首次接入

1. 目标环境为 Go 1.20 和 MySQL 5.6 InnoDB。默认使用 [schema.sql](schema.sql) 创建三张表，账号需要相应读写及 `LOCK TABLES` 权限。`New` 默认不迁移，确需自动建表时显式传入 `WithAutoMigrate(true)` 并配置相应权限。
2. 同一调度域统一使用表前缀，默认 `atm_`。不同区服若共享库但各自调度，使用独立前缀并相应调整建表 SQL。不要绕过 atm 直接向运行表并发插入任务，否则可能破坏建批与抢占间的锁顺序。
3. 批次号由 [artracer](../artracer) 生成。项目应在进程首次生成 ID 前调用 `artracer.SetInstanceId`，给参与生成的进程分配互不重复的 `0～99` 号。首次设置或生成后该值即固定。同一进程内的多个 Manager 共用此值，各自的调度实例 ID 仍须唯一。
4. 每个实例都要注册全部已启用任务，包括只分配给其他实例的任务。执行方法收到原始业务日期，业务库、区服和回调通过闭包或方法值绑定。

下例以两个任务为例。`1002` 依赖当天的 `1001`，两个实例均可竞争执行。

```go
package jobs

import (
	"time"

	atm "github.com/alcoraven/ar-go-tool/artaskmgr"
	"gorm.io/gorm"
)

func NewDaily(db *gorm.DB, id int, loc *time.Location, active, retention atm.TaskHandler) (*atm.Manager, error) {
	return atm.New(db, id, []atm.Task{
		{ID: 1001, Name: "每日活跃", Handler: active},
		{ID: 1002, Name: "留存统计", Handler: retention},
	}, atm.WithLocation(loc))
}

// 由项目在首次部署时调用一次，各实例启动时不要重复新增。
func InstallDaily(m *atm.Manager) error {
	return m.AddTaskConfig(
		atm.TaskConfigInput{Config: atm.TaskConfig{
			TaskID: 1001, Enabled: true, AutoCreate: true,
			StartMinute: 75, InstanceIDs: []int{1, 2},
		}},
		atm.TaskConfigInput{
			Config: atm.TaskConfig{
				TaskID: 1002, Enabled: true, AutoCreate: true,
				StartMinute: 75, InstanceIDs: []int{1, 2},
			},
			Dependencies: []atm.TaskDependency{{TaskID: 1001, DiffDay: 0}},
		},
	)
}
```

`New` 只注册方法、加载配置和处理启动恢复。上例首次写入配置后，安排每个已启动的实例空闲时调用 `m.Refresh()`，成功加载后再调度。`StartMinute: 75` 表示最早在业务日期当天 01:15 执行。默认取服务器本地时区，`WithNowFunc` 返回的时间和时区优先于 `WithLocation`。建议取时函数简单、快速，避免依赖调度连接池。

## 日常操作

| 操作 | 调用方安排 |
| --- | --- |
| 自动建批 | 每个调度域由项目统一触发 `m.CreateDailyBatch("2026-12-24")` 并控制日期防重。按当前表配置分组，默认优先级 1、报错继续。不要让每台服务器都为同一天独立建批。 |
| 手动补算 | `m.CreateBatch(input)` 的每项日期必填，含首尾。批内不能重复出现同一任务和日期。默认优先级 3、报错中断。手动指定的实例列表必须与每项任务配置有交集，记录保留原始指定范围。 |
| 执行 | 项目按需或定时调用 `m.Run()`，每次连续处理可执行任务，遇到实际错误便返回。应检查每次调用的错误。 |
| 配置变更 | `AddTaskConfig` 只新增。`SaveTaskConfig` 完整覆盖已有配置，空依赖会清除原声明。建批读取当前数据库配置，Run 使用本实例最近加载的配置。更新后需安排各实例刷新。 |
| 刷新 | 同一实例的 `Run` 与 `Refresh` 互斥，忙时新调用跳过且返回 nil。一次 nil 不能证明已刷新。刷新失败保留旧配置，项目应选择闲时并保留后续刷新机会。 |

**避免重复计算。** 同一次建批调用的内部重试复用批次号。业务方重新调用会发起新请求。提交结果不明确时先核对已有批次。跨批次相同任务 ID、相同日期的记录可并行执行，若业务写入不能并发，项目应避免重叠补算或自行互斥。

**核对依赖声明。** `DiffDay=0` 表示同日，`1` 表示前一天。只检查直接依赖。缺失或禁用的前置配置会被忽略，指定日期没有前置记录也会放行。项目需核对任务 ID 并及时建批。有效前置在任一批次有等待、执行中或失败记录都会阻塞。后来补算成功不会抵消旧失败记录。已抢占的任务不会因后来创建前置记录而中断。

**避免无人执行。** 变更实例分配前检查旧的等待记录。配置改成 `[2]` 后，原本只允许 `[1]` 的记录没有可执行实例，仍会保持等待，可能阻塞下游及批次结束。禁用任务也不会自动关闭它的等待记录。

## 出错后如何处理

用 `errors.Is` 匹配 [预定义错误](errors.go)。可用 `WithLogger` 注入实现 `Info(...any)` 和 `Error(...any)` 的对象，默认通过标准库打印。

| 现象 | 处理方式 |
| --- | --- |
| `ErrTaskExecute` 或 `ErrTaskPanic` | 查看任务详情和日志。两种报错模式都会结束本次 Run。报错中断在失败结果提交时关闭同批等待记录，报错继续保留它们供其他实例或后续 Run 调度。已抢占任务可正常完成。业务方负责处理已失败记录。 |
| `ErrTaskStateConflict` | 核对实例 ID 是否重复，通过 `GetBatchTaskList` 按 `RunInstanceIDs` 和 `TaskStatusRunning` 查遗留占用。发现自己的遗留占用时，Run 在抢占其他任务前退出，重复调用不会自动清除。 |
| `ErrTableLockTimeout` | 查看其他长事务和锁等待，确认后再安排重试。该错误也匹配 `ErrDatabase`，需要区分时先判断它。 |
| 结果保存失败 | 核对实际业务输出和数据库状态。若未提交，报错中断可能尚未生效，其他实例仍可抢占独立任务。不要据此推断业务方法未执行。 |

若关闭、重建或配置写入已被拒绝，随后回滚、解锁或恢复会话又失败，返回的错误会同时匹配原拒绝原因和 `ErrDatabase`。atm 不会因此重新执行已拒绝的请求。调用方应先判断具体的拒绝原因，再决定是否另行发起操作。

**恢复前务必确认原执行者已停止。** 用原实例 ID 调用 `New` 只处理本实例遗留的执行中记录。在执行中批次内，遗留记录重置为等待，所有合格实例都能重新抢占。在关闭中批次内，遗留记录直接关闭，保留实际执行者和开始时间，不伪造结束时间。最后一项占用清除后批次转为已关闭。成功、失败、关闭的任务不会因初始化自动重跑。

## 升级后的批次状态

沿用原有三张表、索引和五种任务状态，无需迁移历史行。旧版本已经保存的状态 2 保留原值，如需核对历史失败，请结合成功数、总数和任务详情。升级后新结算的批次按下表判断。

| 值 | BatchStatus 常量 | 含义 | 允许的操作 |
| --- | --- | --- | --- |
| 0 | `BatchStatusWaiting` | 尚未启动 | 可抢占 |
| 1 | `BatchStatusRunning` | 已启动，仍有等待或执行中任务 | 可抢占、主动关闭。无在跑任务时可重建 |
| 2 | `BatchStatusFinished` | 正常结束，全部成功 | 查询 |
| 3 | `BatchStatusFailed` | 异常结束，无等待或执行中任务，未全部成功 | 主动关闭或重建 |
| 4 | `BatchStatusClosing` | 关闭已生效，等待在跑任务结算 | 查询，不再抢占 |
| 5 | `BatchStatusClosed` | 已关闭，包括重建后的原批次 | 查询 |

只查正常结束传 `BatchStatusFinished`。合查两类结束时用 `atm.BatchQuery{Statuses: []atm.BatchStatus{atm.BatchStatusFinished, atm.BatchStatusFailed}}`。任务失败仍会阻塞有效直接依赖，其他批次同日同任务的阻塞各自生效。可用 `GetBatchTaskList` 按原批次号查已关闭任务的执行实例、时间及详情。

## 失败批次的处理边界

项目负责报警、排查失败原因、修复代码、部署和重启。重启不会自动重试已保存的失败任务。报错中断会关闭同批等待记录，这些记录随即不再阻塞下游。项目应检查下游是否已经抢占或执行，自行决定是否补算。

### 主动关闭和原子重建的选择

| 业务目的 | 调用方的选择和责任 |
| --- | --- |
| 放弃未成功的任务 | 调用 `CloseBatch` 主动关闭原批次。关闭提交后，等待、失败记录立即解除阻塞，已抢占的任务继续执行。批次关闭期间若有实例退出，使用原实例 ID 初始化时会关闭该实例的遗留占用。 |
| 修复后重算，并保持已有的依赖阻塞 | 直接调用 `RebuildBatch`。不要先关闭原批次。atm 取得锁后如发现任务仍在执行，会拒绝本次操作并保持原状。项目稍后重试，无需暂停所有调度实例。 |
| 分别关闭和另行建批 | 两次调用之间下游可能被抢占，项目需自行协调这个间隔内的调度。已关闭的批次不能再次作为原批次调用“关闭并重建”。 |

“关闭并重建”由 atm 保证原批次关闭和新批次创建同时提交，原有的有效依赖不会在切换时短暂失效。它不会撤销此前已取得的执行权，也不会自动补算已执行的下游任务。

### 两种操作的调用示例

以下函数分别供业务方选择，不能对同一原批次先调用 `Abandon` 再调用 `Recalculate`。

```go
package jobs

import (
	"errors"
	"fmt"

	atm "github.com/alcoraven/ar-go-tool/artaskmgr"
)

func Abandon(m *atm.Manager, oldID string) error {
	if err := m.CloseBatch(oldID); err != nil {
		return fmt.Errorf("放弃批次 %s 失败: %w", oldID, err)
	}
	// 可能仍有在跑任务，用 GetBatchList 查询关闭进度。
	return nil
}

func Recalculate(m *atm.Manager, oldID string) (string, error) {
	id, err := m.RebuildBatch(atm.RebuildBatchInput{
		BatchID: oldID, CreatorID: 1001, CreatorName: "管理员",
	})
	switch {
	case errors.Is(err, atm.ErrBatchHasRunningTasks):
		return "", fmt.Errorf("还有任务在执行，稍后重新检查: %w", err)
	case errors.Is(err, atm.ErrTableLockTimeout):
		return "", fmt.Errorf("检查调度库锁等待: %w", err)
	case errors.Is(err, atm.ErrDatabase):
		return "", fmt.Errorf("先按错误中的新旧批次号核对提交结果: %w", err)
	default:
		return id, err
	}
}
```

- 两个方法都接收一个原批次号，独立于 `Run` 和 `Refresh` 的忙时跳过机制。用 `errors.Is` 区分不存在、未启动、正常结束、关闭中、已关闭，对应 `ErrBatchNotFound`、`ErrBatchNotStarted`、`ErrBatchFinished`、`ErrBatchClosing`、`ErrBatchClosed`。独立重复调用按当时状态返回错误。
- 关闭不等待业务结束。关闭中成功的任务计入成功数量，失败或 panic 的任务存为关闭并保留详情，`Run` 仍返回 `ErrTaskExecute` 或 `ErrTaskPanic`。即使在跑任务全部成功，最终也为已关闭。异常结束批次关闭后保留原结束时间。
- 主动关闭成功只记一条成功日志。明确收到提交成功回执时，`关闭任务数` 表示本次实际从等待或失败转为关闭的数量，可以为 0。仅通过复查确认批次已进入关闭中或已关闭时，日志只含原批次 ID、剩余执行中数量与当前批次状态。缺少数量字段时不能按 0 统计。
- 重建接受自动或手动批次。只把原等待、失败和已关闭项逐条复制到一个新批次，不补日期、不复制成功项。新名称为空时使用 `重建批次_{新批次号}`。新批次继承优先级和模式，新任务保留原日期、可执行时间、排序、优先级和完整实例范围，清空执行记录。新名称和创建人名称须为有效 UTF-8，分别至多 255 和 100 个字符。
- 重建只校验待复制项。缺失或禁用配置、未注册、实例无交集、实例配置无效分别匹配 `ErrTaskConfigNotFound`、`ErrTaskNotRegistered`、`ErrNoMatchingInstance`、`ErrInvalidTaskConfig`，任一不合格整批拒绝。原范围 `[1,2]` 与现配置 `[2,3]` 有交集时仍保存 `[1,2]`，刷新后只有实例 2 可执行。重建不刷新运行快照。
- 单次重建会同时锁定配置和两张运行表，其他调度读写可能等待。单次表锁申请共用约 10 秒预算。内部重试沿用同一新号，最终失败返回空串和错误。若提交结果不明，先按错误上下文核实新旧记录，再决定后续操作。
