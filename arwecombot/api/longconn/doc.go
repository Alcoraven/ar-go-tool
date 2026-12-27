// Package longconn 为企业微信智能机器人 API 模式提供 WebSocket 长连接。
// 兼容 Go 1.20，使用方只需导入本包。
//
// 先用 NewClient 和 WithCredentials 初始化，在 Dial 前注册回调或启用 Callbacks。
// Dial 成功表示认证完成。Client 负责心跳及异常断线恢复，被顶替后不会抢回连接。
// 首次 Dial 失败可手动重试。自动重连订阅遇到平台拒绝时，仅系统繁忙（-1）允许连续再试三次。
// 最终退出时应调用 Close，再从回调外使用带超时的 Wait。
//
// 回调和通道独立投递，同一消息可能在两处被处理。业务方负责幂等、授权、
// 回调退出和业务超时。群消息以 ChatID 定位群，UserID 是操作者。
// RawJSON、下载地址、AESKey 和平台错误原文可能含敏感信息。
// 使用多个进程时，在生成任何标识之前由应用协调 artracer 的实例号。
//
// Send 系列方法有批次和单目标两级结果。发送成功表示平台确认接收。
// 已开始写入后没有应答时用 errors.Is 判断 ErrUnconfirmed，避免自动重复投递。
// 业务请求的 ErrACKTimeout 仅表示该请求自身等待超时。心跳失败详情见 OnDisconnected。
// 详见包外示例与 arwecombot/README.md。
package longconn
