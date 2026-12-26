# arwecombot 企业微信机器人

`arwecombot` 按机器人模式组织目录，同一模式下再按接入方式划分 Go 包。目前支持**智能机器人 API 模式下的 WebSocket 长连接**，对应 [api/longconn](./api/longconn/)。

## 目录结构

```text
arwecombot/
├── README.md
├── api/                   # 智能机器人 API 模式
│   ├── longconn/          # WebSocket 长连接（已实现）
│   └── callback/          # HTTP 回调（规划中）
├── webhook/               # 群机器人 Webhook 推送（规划中）
├── message/               # 跨模式共享的消息模型（按需提取）
└── internal/              # 模块内部共享的实现（按需提取）
```

标注为“规划中”或“按需提取”的目录尚未创建。

## API 模式 · WebSocket 长连接

```go
import "github.com/alcoraven/ar-go-tool/arwecombot/api/longconn"
```

调用 `longconn.Dial` 建立连接并完成认证订阅。每个 `Client` 管理一条连接，通过 `Callbacks()` 向调用方传递文本消息和单选卡片提交事件。调用方负责业务分发和断线重连。

### 文件职责

| 文件 | 职责 |
| --- | --- |
| [doc.go](./api/longconn/doc.go) | 包说明和调用方职责 |
| [client.go](./api/longconn/client.go) | 建立和关闭连接、认证订阅、心跳维护、回调分发 |
| [frame.go](./api/longconn/frame.go) | 定义协议帧和错误类型，解析回调消息 |
| [request.go](./api/longconn/request.go) | 发送请求、等待应答（ACK）、处理超时和并发写入 |
| [markdown.go](./api/longconn/markdown.go) | Markdown 内容校验、转义、主动推送和被动回复 |
| [file.go](./api/longconn/file.go) | 文件分片上传和文件消息发送 |
| [card.go](./api/longconn/card.go) | 模板卡片的公共结构、发送与回复，以及单选卡片的交互和更新 |
| [card_text.go](./api/longconn/card_text.go) | 文本通知型卡片的定义、校验和序列化 |
| [card_news.go](./api/longconn/card_news.go) | 图文展示型卡片的定义、校验和序列化 |
| [compat.go](./api/longconn/compat.go) | 文件分片大小计算使用的兼容函数 |
| [client_test.go](./api/longconn/client_test.go) | 订阅、心跳、应答匹配和连接关闭测试 |
| [request_test.go](./api/longconn/request_test.go) | Markdown 推送、回复和写入失败测试 |

## 功能规划（尚未实现）

### 智能机器人 API 模式 · HTTP 回调

计划在 `api/callback` 中提供可挂载到 Go HTTP 服务的回调处理器，适用于已有 HTTP 服务、希望通过回调地址接收机器人消息的项目。

1. 配置回调地址时，响应企业微信发起的验证请求。
2. 收到回调后，校验请求签名、解密消息，将文本消息和卡片交互事件交给业务处理函数。
3. 需要被动回复时，将业务处理结果封装为回调响应，完成加密和签名。

### 群机器人 · Webhook 推送

计划在 `webhook` 中提供面向指定群聊的推送客户端，适用于构建结果通知、运行告警和定时报表等场景。

- 通过群机器人的 Webhook 地址发送文本、Markdown、图片和图文消息。
- 发送文本消息时指定需要提醒的成员。
- 上传文件并使用返回的媒体标识发送文件消息。
- 解析发送结果，区分网络请求失败和企业微信返回的业务错误。

## 如何扩展

- **新增接入方式**时，在对应模式下增加子包。例如，智能机器人的 HTTP 回调接入放在 `api/callback`，与 `api/longconn` 并列。
- **新增机器人模式**时，在 `arwecombot` 下增加独立目录。例如，群机器人 Webhook 推送放在 `webhook`。
- **多个模式需要复用代码**时，将对外共享的消息模型提取到 `message`，将模块内部的公共实现放入 `internal`。仅供 API 模式复用的协议代码可放在 `api/internal`。

各接入包分别维护自己的配置、消息收发和协议校验逻辑。连接管理、心跳和 ACK 处理由 `api/longconn` 负责。
