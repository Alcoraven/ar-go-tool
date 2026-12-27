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

包兼容 Go 1.20，适用于企业微信智能机器人 API 长连接。一个 Client 对应一个机器人，一次临时断线只替换物理连接。完整的包外示例见 [example_test.go](./api/longconn/example_test.go)，协议参考[企业微信长连接说明](https://developer.work.weixin.qq.com/document/path/101463)。

### 接收指令和回复

```go
func run(ctx context.Context, botID, secret string) error {
    c, err := longconn.NewClient(longconn.WithCredentials(botID, secret))
    if err != nil {
        return err
    }
    defer c.Close()
    stopped := make(chan struct{})
    if err = c.OnClosed(func(longconn.LifecycleEvent) { close(stopped) }); err != nil {
        return err
    }
    if err = c.OnText(func(bot *longconn.Client, m *longconn.TextMessage) error {
        if m.Content != "状态" {
            return nil
        }
        op, cancel := context.WithTimeout(ctx, 10*time.Second)
        defer cancel()
        return bot.ReplyMarkdown(op, m, "服务在线").Err
    }); err != nil {
        return err
    }
    if err = c.Dial(ctx); err != nil {
        return err
    }
    select {
    case <-ctx.Done():
    case <-stopped:
    }
    if err = c.Close(); err != nil {
        return err
    }
    wait, cancel := context.WithTimeout(context.Background(), 10*time.Second)
    defer cancel()
    if err = c.Wait(wait); err != nil {
        return err
    }
    return c.Err()
}
```

示例还需导入 `context` 和 `time`。凭证来自应用配置。多进程部署时由应用在首次生成标识前协调 `artracer.SetInstanceID`，每个实例使用不同的 0～99 编号。不要在日志里输出 Secret、RawJSON、文件 URL、AESKey、错误原文或完整堆栈。

- **建连**　在 Dial 前注册所有处理器。首次认证失败可以在同一 Client 上再拨号。上线后 Dial 的 Context 不再控制连接。正常断线自动恢复，被顶替时停止。一个机器人只应有一个在线实例。
- **重连**　自动重连订阅遇到系统繁忙（错误码 `-1`）时，按退避间隔最多再试 3 次，并受 `WithMaxReconnectAttempts` 本轮总次数限制。网络故障打断连续繁忙计数，已用次数仍计入本轮。其他平台错误立即终止。手动 Dial 失败直接返回。
- **消费**　OnText、OnEnterChat、OnTemplateCard 允许多个处理器。每条消息按注册顺序处理，不同消息可并发，默认 20 条。每个处理器需自行控制超时、退出和资源回收。另可在 Dial 前调用 `messages, err := c.Callbacks()`，通过类型断言处理只读通道。回调和通道各收到一份，避免两处重复执行同一业务。
- **可靠性**　两路按 MsgID 分别去重 10 分钟，满时丢新并计数，重推只补未成功入队的路径。OnError 接收解析、回调和队列异常，Dropped 分别统计三类丢弃。业务方自行保证跨进程幂等和持久化。
- **停机**　Close 可重复调用并允许从回调中发起。请在回调外 Wait，等待超时不会取消后台排空。外部 Channel 和独立下载由调用方管理。

### 发送与交互

| 业务意图 | 调用方式和注意事项 |
| --- | --- |
| 给用户和群发送 | `targets := []longconn.ChatTarget{longconn.User(userID), longconn.Group(chatID)}`。调用 `results, err := c.SendMarkdown(ctx, targets, text)`，先检查批次错误，再按下标检查每个 SendResult.Err。重复目标会发多次，所有批次共享 10 个并发名额。 |
| 回复同一条指令 | 普通回复和流式首发只接受收到的文本消息。回复沿用原 ReqID，在 24 小时内发起。已确认后可多次使用同一个 ID。Markdown 上限 20,480 字节，按需显式调用 EscapeMarkdown。 |
| 持续更新进度 | `s, r := c.ReplyStream(ctx, msg, "处理中")`。每步检查 Err，确认后才能 Append 或 Finish。Update 全量替换。10 分钟内由调用方结束。首次超时也可能返回流对象，依 Status 判定，避免直接重发。 |
| 卡片 | 传五类具体卡片指针，或用 ParseTemplateCard 解析内层 JSON。交互目标各有独立 TaskID。更新须传原事件和完整卡片，在首次收到该 MsgID 后 5 秒内开始写入。补投和重连不延长时限。群聊省略成员表示更新全体。 |
| 文件 | `c.SendFile(ctx, targets, longconn.LocalFile(path, ""))` 共用一次上传。取得上传名额时复核发送额度。全部超限时跳过上传，仍校验本地文件。文件无效时返回方法级错误，合法时逐项返回 ErrRateLimited。本地大小范围为 5 字节至 20 MiB，平台仍可能拒绝。可用 UploadedFile 复用独立 UploadFile 返回的素材。 |
| 引用文件 | 直接文件消息被忽略。先校验操作者、指令、引用类型与来源，再调用 `longconn.DownloadFile(ctx, file.URL, file.AESKey, savePath)`。同名文件不会被覆盖，目标目录需支持硬链接。 |

按会话合并计数，最近一分钟最多 30 条，一小时最多 1,000 条。开始写入消息时才扣额，同一流刷新和事件更新不计本地额度。

用 `errors.As` 读取 `*longconn.APIError`。已写但未收到确认时，用 `errors.Is` 判断 ErrUnconfirmed。若本次请求自身等待应答超时，还会匹配 ErrACKTimeout。心跳超时或被拒造成断线时，具体原因见 OnDisconnected。已写且未到期的业务请求只报告未确认和断线。复用的 ReqID 写后未确认时返回 ErrRequestPending，直到原连接收到迟到应答或被替换。只对明确未写入的临时故障执行有限重试。

### 从旧版迁移

| 原调用 | 新版 |
| --- | --- |
| 包级 Dial 和 Config | NewClient 配合 Option，注册后调用 Client.Dial |
| 固定 Callback 和单返回值 Callbacks | 三种业务回调或带错误返回的只读 Message 通道 |
| 单目标发送与单个 error | 切片目标、逐个 SendResult 和批次错误 |
| 用 ReqID 手动 Reply | 传原始消息给 ReplyMarkdown、ReplyFile、ReplyTemplateCard 或 ReplyStream |
| 专用单选卡片、手填 TaskID | 通用卡片、OnTemplateCard、UpdateTemplateCard 和返回的 TaskID |
| 写入前业务钩子、调用方重连 | 应用先做权限与业务校验，由 Client 处理连接恢复 |
| 单一丢弃数 | Dropped 返回 Callback、Channel、ErrorEvent 三个累计计数 |

### 自测

在仓库根目录执行 `go test -count=1 ./arwecombot/api/longconn/...`。默认用例仅使用回环服务与临时文件。真实联调用例带 `awb_live` 构建标记，还需显式选择模式、提供专用测试凭证和授权目标。不要使用线上机器人的凭证。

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
