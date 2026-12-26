// Package longconn 提供企业微信智能机器人 API 模式的 WebSocket 长连接客户端。
//
// 每个 Client 管理一条连接，负责认证订阅、心跳、消息收发、文件上传和模板卡片交互。
// 调用方负责断线重连和业务消息分发。
package longconn
