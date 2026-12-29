# WebSocket 会话机制与诊断

## `websocket-cached` 和 `websocket` 分别表示什么

`websocket-cached` 是生效的请求策略，表示允许使用连接池及自动增量。抓包和用量记录的
`upstream_transport` 根据实际尝试的 URL、传输事件记为 `websocket` 或 `sse`。看到记录从
`websocket-cached` 变成 `websocket`，不能据此判断复用失效；该字段在握手前即可更新，
还需要结合状态码和请求结果判断传输是否成功。

每轮应分别观察以下信息：

| 信息 | 诊断字段 | 含义 |
| --- | --- | --- |
| 生效策略 | `requested_mode`、`transport_source` | 账号、API Key 或全局设置选出的模式 |
| 尝试的传输 | `wire_transport`、`phase` | WebSocket 或 HTTP/SSE，以及准备、发送等阶段 |
| 连接是否复用 | `connection_reused`、`connection_id` | 是否借到同一条已握手的上游连接 |
| 输入发送方式 | `continuation_mode`、`reason` | 全量、自动增量、显式 parent，以及选择原因 |
| 上游缓存用量 | 最终 usage 的 cached tokens | 上游报告的缓存计数，与连接池命中是独立事实 |

例如 `connection_reused=true`、`continuation_mode=full` 是有效组合：连接可以复用，
但历史或生成参数发生变化时，本轮仍发送完整输入。

HTTP/SSE 入站同样支持上游 WebSocket 复用。客户端可以在读到成功的
`response.completed` 后关闭 HTTP 响应，无需为了保留上游连接继续等待 HTTP EOF。
网关仅在真实成功终态的写入和 Flush 期间暂缓普通客户端取消；两者成功后，
该 HTTP 请求的正常关闭不再打断连接归池。生成中取消、终态写入或 Flush 失败、
截止时间到达和服务关闭仍按原来的中止规则处理。规则丢弃终态或把非终态改成
completed 不会提前解除这种取消传播。

## Pi 的会话边界

请求模式的优先级是 **账号协议覆盖 → API Key transport → 全局运行时设置**。
账号设置为 WS 会选择 `websocket-cached`；API Key 单独设置为 `websocket` 时采用逐请求新建连接。
静态配置 `upstream.websocket_pool: false` 会关闭池化，模式字符串本身不代表该开关开启。

逻辑会话来源依次是：

1. body 的 `prompt_cache_key`。
2. `session-id`、`session_id`、`x-session-id`。
3. `x-client-request-id`。
4. 同一条下游 WebSocket 的内部 ID，或 HTTP 请求的新随机 ID。

只有逐次变化的 `x-client-request-id`，或 HTTP 完全没有稳定线索时，不能跨 HTTP 请求找到
同一个池作用域。下游 WS 的私有连接 ID 还参与作用域计算，因此重连下游会产生新作用域。
显式提交最近一次成功响应的 `previous_response_id`，经账号、Key、身份与本地活跃连接验证后，
可以定位原连接。两个独立下游 WS 只提供相同 hint，不会自动合并其隐式响应链。

池 key 还包含客户端 Key、上游账号和身份摘要。账号亲和是优先原账号；繁忙、不可用或调度条件
变化时仍可换账号。更换账号、凭据、代理、endpoint 或参与身份的握手头，都可能进入另一条池 lane。
显式 parent 则要求原账号和原连接仍可用。共享会话元数据不能恢复另一进程已经丢失的 socket。

自动增量还要求当前完整输入匹配“上一轮 input + 上一轮 output”，且推理选项与协议配置兼容。
因此同一个会话 ID、同一账号、同一连接，也不保证每轮都能发送增量。

## 新增诊断怎么查看

捕获开启时，在传输记录详情的「处理链路」中查看 **`internal / transport / ws_session`**。
它保存为内部 JSON 诊断，不进入上游响应事件、客户端输出、规则事件回放或用量统计。
捕获关闭时可使用结构化日志；正常决策是 Debug，全量恢复和 HTTP/SSE 回退是 Warn。

| 字段 | 用法 |
| --- | --- |
| `request_id` | 网关用量记录的请求 ID，关联日志与同一次业务请求 |
| `account_id`、`client_key_id` | 数字账号与 Key ID |
| `instance_id`、`connection_id` | 区分网关进程及实际上游 socket |
| `session_source` | 入站逻辑会话线索的来源枚举，不包含原始值 |
| `client_transport` | 客户端传输类型，结合会话来源判断 HTTP 或下游 WS 的范围 |
| `session_scope_fp` | 当前已准备请求的池作用域短摘要；显式 parent 路径可能已经采用续接信息 |
| `identity_fp` | 上游凭据、地址、代理与握手身份的短摘要 |
| `pool_key_fp`、`pool_scope_source` | 实际使用的池 key 摘要；显式 parent 可从可信 continuation record 取原 key |
| `attempt` | 从 1 开始的传输尝试序号，包括未发送请求的失败握手；不是计费或生成次数 |
| `phase`、`reason` | 当前阶段与有证据的决定原因 |
| `error_code`、`http_status`、`close_code` | 白名单错误码、HTTP 状态和 WebSocket 关闭码，不包含上游错误正文 |

`session_source` 描述入站 hint，显式续接时应同时查看
`pool_scope_source=continuation_record` 和 `continuation_mode=explicit_parent`。
不要把入站 `session_scope_fp` 当作显式续接使用的原池 key。

常见阶段：

| `phase` | 含义 |
| --- | --- |
| `prepared` | 已选好连接及请求形状，尚未确认写出 |
| `sent` | 本次 WebSocket 写操作成功；仍不等于上游已经完成生成 |
| `probe_inconclusive` | Pong 超时但自动增量已精确匹配，在原连接只尝试发送一次，不重播 |
| `probe_failed` | 复用连接未通过发送前存活检查，本轮尚未发送 `response.create` |
| `reconnect` | 旧连接已失效，网关准备沿同一账号和代理重新连接 |
| `write_failed` | `response.create` 写操作失败，发送及执行结果可能不确定 |
| `read_failed` | 读取响应失败；日志区分超时、连接关闭、过大帧等原因，执行结果不明时不重放 |
| `prepare_failed` | 连接获取、握手或请求准备失败 |
| `fallback_full` | 自动增量被明确拒绝，准备换连接恢复原完整输入 |
| `fallback_sse` | 符合发送前回退条件，准备 HTTP/SSE |
| `baseline` | 是否保留下一轮自动增量需要的基线 |
| `discarded` | 连接被池丢弃；异步淘汰只输出日志，不异步调用请求抓包 |

`baseline / retained` 表示当时保存了增量基线，不保证该连接之后一直存活到下一轮。
基线只保留原 input 的有序完整内容摘要和项数，以及推理选项、上轮输出等信息，不保存内联图片副本；预算限制的是保留的基线，而不是请求的上传大小。修改图片、顺序、工具输出或选项，不能沿用旧前缀。
跨请求确认复用时，仍应核对下一轮的 `sent`、`connection_reused` 和连接 ID。

常见原因：

| `reason` | 排查方向 |
| --- | --- |
| `no_entry` | 这个 key 当时没有可用连接；对比前后账号、身份和作用域摘要 |
| `pool_disabled`、`mode_unpooled` | 池开关关闭，或生效策略要求新建连接 |
| `matched` | 历史与参数匹配，可发送自动增量 |
| `no_baseline` | 找到连接，但没有自动增量基线 |
| `options_mismatch` | 模型、指令、工具或其他推理参数发生变化 |
| `history_length_mismatch` | 当前历史短于之前 input 与 output 总项数 |
| `input_prefix_mismatch` | 旧请求的 input 前缀内容或顺序不同 |
| `generated_output_mismatch` | 上轮生成的 output 内容不同，或含无法安全省略的元数据 |
| `baseline_invalid` | 保留的基线不可解析 |
| `profile_mismatch` | 请求与旧基线的协议转换配置不兼容 |
| `unknown_output` | 终态没有可用的完整 output，无法建立基线 |
| `baseline_too_large`、`baseline_budget_exceeded` | 基线超过单条或总保留预算 |
| `terminal_not_ready` | 没有成功交付且可用于续接的终态 |
| `idle_timeout`、`max_age`、`capacity` | 空闲、寿命或池容量引发连接淘汰 |

`no_entry` 本身不能证明是账号变化、过期或重连造成的。异步池日志按 `pool_key_fp`、
`connection_id` 关联；跨请求则比较安全摘要。诊断日志不记录 prompt、工具参数、原始会话值、
Authorization 或代理凭据。抓包原有的真实请求、响应记录仍受其捕获开关和大小限制控制。

### 日志配置

默认 Info 级别能看到回退警告。正常复用、全量/增量选择及池淘汰需要 Debug：

```yaml
services:
  pi-gateway:
    environment:
      PI_GATEWAY_LOG_LEVEL: debug
```

将以上设置加入实际部署使用的 Compose 服务定义或 override，然后用原来的 Compose 文件组合
重建网关服务。仅在 `.env` 写该变量，默认 Compose 不会自动把它传入容器。
重建进程会清空活跃连接池，可先保留日志，再连续发送同一会话的两轮请求进行复现。

```bash
docker compose logs --since=30m --tail=1000 pi-gateway
docker compose logs -f --tail=200 pi-gateway
```

若部署使用多个 Compose 文件，日志命令也应使用相同的 `-f` 组合。通过实际加载的 YAML
配置启动时，也可设置 `logging.level: debug`。正常 Debug 日志无需一直开启。

## 参考项目的机制

以下是 2026-12-09 对固定源码版本的比较，没有执行这些参考项目的线上账号请求。

| 项目与版本 | 会话/连接机制 | 值得参考的部分 |
| --- | --- | --- |
| [Magpie `4a5e2712`](https://github.com/yetone/magpie/tree/4a5e2712b5feb4f6d5a99681a5a9ed9feeb6ba94) | 保留池按 endpoint、凭据、session/thread 等身份划分；匹配完整历史后自动转 delta | 将连接复用与真实发送字节分别记录；常驻 reader 与 Ping/Pong 保活 |
| [Sub2API `87d122de`](https://github.com/Wei-Shaw/sub2api/tree/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5) | 账号连接池、lease、响应/会话到连接映射；原生 ingress 有发送前检查 | 独立记录传输、连接 ID、是否复用、idle/age、会话来源和续接原因 |
| [CLIProxyAPI `4b6f627d`](https://github.com/router-for-me/CLIProxyAPI/tree/4b6f627dd4bd86c76248fd5f3e1fbbc01545bdc2) | 原生下游 WS 使用独立 execution session，关闭下游时释放；连接绑定 auth、URL、proxy 和 SIWC 模式 | `reused=true/false`、断连原因、最近事件及终态状态；持续读上游控制帧 |

Magpie 的[保留池](https://github.com/yetone/magpie/blob/4a5e2712b5feb4f6d5a99681a5a9ed9feeb6ba94/internal/gateway/codex_socket_keep.go)
不把每条下游连接随机 ID 放入 key，但仍要求历史匹配。其
[常驻 reader/watch](https://github.com/yetone/magpie/blob/4a5e2712b5feb4f6d5a99681a5a9ed9feeb6ba94/internal/gateway/codex_socket_alive.go)
能在空闲时发现关闭。复用当轮的一次主动 probe 位于
[`response.create` 写入之后](https://github.com/yetone/magpie/blob/4a5e2712b5feb4f6d5a99681a5a9ed9feeb6ba94/internal/gateway/codex_socket.go#L548-L570)，
其未向下游交付响应前的宽泛恢复条件，不能证明上游尚未执行生成。

Sub2API 的
[连接诊断](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/backend/internal/service/openai_ws_forwarder_v2.go#L270-L310)
和
[ingress preflight](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/backend/internal/service/openai_ws_forwarder_ingress.go#L1933-L2035)
区分得更明确：特定空闲续请求在 create 前 Ping，失败后只有完整 replay history 与工具上下文
可以证明时才移除 parent、换连接发 full；上下文不足时明确失败。

CPA 的
[会话连接实现](https://github.com/router-for-me/CLIProxyAPI/blob/4b6f627dd4bd86c76248fd5f3e1fbbc01545bdc2/internal/runtime/executor/codex_websockets_session.go)
记录连接复用、target_changed、断连原因和最后事件；
[原生下游 WS handler](https://github.com/router-for-me/CLIProxyAPI/blob/4b6f627dd4bd86c76248fd5f3e1fbbc01545bdc2/sdk/api/handlers/openai/openai_responses_websocket.go)
为每次下游连接创建 execution session，并在退出时关闭它。
这些机制不能概括成所有 HTTP、SIWC、native WS 路径都采用同一套续接策略。

Pi 不在空闲期间持续发送心跳。借到一条经代理的旧连接时，网关会在发送 `response.create` 前
等待匹配的 Pong，最多 2 秒且不超过握手超时。如果未及时收到匹配 Pong，但原连接上的历史和选项
已精确匹配，网关只在该连接尝试一次自动增量，不把缺少 Pong 当成连接已死。对端真的已关闭、
发送前明确发现断线时，仍按同一账号和代理重连一次，用原始完整输入恢复。没有匹配的增量基线时，
探测超时仍按完整请求恢复；显式依赖旧连接的 `previous_response_id` 不会被转移到新连接。

`probe_failed` 会保留发送前的 `history_decision`，可以单独判断是否曾匹配历史；`reconnect / reuse_probe_failed`
本身不能证明代理服务故障。若请求已经尝试写出，而上游断线或未返回结果，网关不自动重发结果不确定的生成。
只有明确拒绝自动续接、且尚未执行生成的上游错误，才允许恢复完整输入。
