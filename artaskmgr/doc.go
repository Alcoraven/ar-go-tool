// Package artaskmgr 基于 GORM 和 MySQL InnoDB 管理按业务日期执行的依赖任务。
//
// 项目为同一调度域的每个活跃实例分配唯一 ID，注册任务后调用 New。
// 配置变更由项目安排各实例 Refresh。CreateDailyBatch 按组创建每日批次，
// CreateBatch 创建手动补算批次，Run 在实例空闲时逐条抢占并执行。
// CloseBatch 放弃剩余任务。需要保留已有依赖阻塞时，直接调用 RebuildBatch。
//
// 调用方负责触发时机、跨调用建批去重和业务幂等。实例退出后，确认原执行者
// 已停止，再用原实例 ID 调用 New。执行中批次的遗留占用重置为等待，
// 关闭中批次的遗留占用直接关闭。
package artaskmgr
