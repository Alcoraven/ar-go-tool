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

在 MySQL 5.6 中，可用下列语句抽查当前会话。预期结果为 `REPEATABLE-READ` 和 `1`。

```sql
SELECT @@SESSION.tx_isolation, @@SESSION.autocommit;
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

**恢复前务必确认原执行者已停止。** 用原 ID 重新初始化会将本实例遗留的执行中记录重置为等待。所有合格实例都能重新抢占并从头执行。成功、失败、关闭的记录不会因初始化自动重跑。
