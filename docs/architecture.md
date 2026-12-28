# Mote 架构与协议边界

Mote 是单二进制 Go Agent 运行时，同时服务本地终端 Coding 与外部宿主/Web 集成。两者共享执行引擎、工具注册表、权限策略、追踪与会话存储。`mote serve` 的部署边界为**一个实例、一个受信任工作区**；多租户控制面由独立 `platform/gateway`（`cmd/mote-gateway`）或外部云平台（如 `mote-cloud`）承担。

## 模块分层

| 层 | 位置 | 职责 |
|---|---|---|
| 入口 | `cmd/mote`、`cmd/mote-server`、`internal/cli`、`internal/transport` | TUI、headless、ACP、JSON-RPC、HTTP、SSE、同源 WebSocket 和嵌入式 Web Terminal |
| 嵌入 | `pkg/mote`、`sdk/python`、`sdk/typescript` | Go SDK；Python 同步/异步 HTTP、子进程 RPC 与网关客户端；TypeScript HTTP/SSE、JSON-RPC 与网关客户端 |
| 组装 | `internal/core/runtime` | 解析配置、装配工具和扩展、管理模型、`GoalRunner`、子 Agent 与共享运行环境 |
| 执行 | `internal/core/engine`、`internal/llm` | 多步循环、策略门控、审批、上下文压缩/溢出恢复、追踪与文件回退 |
| 能力 | `internal/tools`、`internal/memory`、`internal/mcp`、`internal/plugins`、`internal/skills`、`internal/runtimeenv` | 本地/网页/浏览器/Codemode 工具、跨会话个人记忆、远程 MCP（含 OAuth 2.1）、MoeJS 插件、内置与外部技能、共享 Python/Node 运行环境 |
| 边界与存储 | `internal/security`、`internal/sandbox`、`internal/store`、`internal/workspace` | 工作区信任、污点与策略、OS 子进程沙箱、SQLite/内存存储、原子批次写入 |
| 平台控制面（可选） | `platform/gateway`、`cmd/mote-gateway` | 独立多租户网关：认证/RBAC、会话归属、配额、SSE/审批代理、签名对象存储与每工作区 Docker 运行器 |

## 依赖规则

依赖严格向下流动，由 [包白名单](../internal/architecture/dependencies_test.go) 和 [跨层规则](../internal/architecture/layers_test.go) 在 `go test ./...` 中强制检查：

| 层级 | 包 | 允许依赖与约束 |
|---|---|---|
| 叶子基础 | `internal/protocol`、`internal/config`、`internal/runtimeenv`、`internal/diff`、`internal/proc`、`internal/clipboard`、`internal/version`、`internal/workspace` | 不导入其他内部业务包 |
| Provider | `internal/llm` | 仅 `internal/config`、`internal/protocol` |
| 执行引擎 | `internal/core/engine` | `config`、`llm`、`protocol`、`security`、`store`、`tools`、`workspace`；禁止导入 `core/runtime`、具体工具子包、transport 或 CLI |
| 组装运行时 | `internal/core/runtime` | 装配引擎与能力层；禁止导入 `internal/transport`、`internal/cli`、`cmd` 或 `platform` |
| 能力叶子 | `internal/tools/*`、`internal/memory`、`internal/mcp`、`internal/plugins`、`internal/skills` | `internal/tools/*` 禁止导入 `internal/core`、`internal/transport`、`internal/cli`、`internal/mcp`、`internal/plugins`、`platform`、`pkg`、`cmd`；`internal/memory` 仅依赖 `config`、`protocol`、`tools`；`internal/mcp` 复用 `internal/security` 私网出口防护 |
| 传输面 | `internal/transport/{tui,headless,acp,rpc,httpapi}` | 互为平级，禁止互相导入或导入 `internal/cli`。通过 Runtime 访问 Engine 和 Provider |
| 组合根 | `internal/cli`、`cmd/mote*` | 仅 `cmd/mote` 与 `cmd/mote-server` 可导入 `internal/cli` |
| 公开 SDK | `pkg/mote` | 仅依赖 `core/runtime`、`llm`、`mcp`、`protocol`、`tools`；不得被内部包导入 |
| 独立控制面 | `platform/gateway`、`cmd/mote-gateway` | 禁止导入内核 `internal/core`、`internal/transport`、`internal/cli` 或工具包；只允许共享 `internal/protocol` |

### 如何检查依赖变更

- `go test -count=1 ./internal/architecture` 扫描各平台生产 Go 文件的仓库内导入（自动跳过 `testdata`、隐藏目录及构建输出目录）。新增包、越权依赖、失效包和未使用的白名单项都会失败。测试文件不计入生产依赖。
- `TestTransitiveLayerBoundaries` 检查跨平台依赖图，报告一条最短违规路径。CLI、Transport 与公开 SDK 到 Engine、LLM 和具体工具的路径必须经过 Runtime，多条路径分别受约束；`platform/*` 与 `cmd/mote-gateway` 禁止传递触达除 `internal/protocol` 外的任何内核包；Engine 与 `internal/tools` 不能经辅助包引入具体工具、扩展实现或 Runtime。
- `TestLayerAPI` 检查 Go AST 级契约：`Runtime.engine` 保持非导出，由编译器强制 CLI、Transport 与 `pkg/mote` 通过 [Runtime](../internal/core/runtime/transport.go) 访问引擎操作与回合类型；接入层、Engine、SessionBus 与 `pkg/mote` 禁止直接构造 Provider（含 `NewProvider` 与具体 Provider 结构体）、工具注册表或依赖具体 SQLite/内存存储类型；接入层与 Engine 禁止注册或变更工具注册表（外部包选择器如 `sql.Register` 除外）。HTTP 队列、调度及事件总线仍可使用存储接口。
- 评审新增依赖时，先说明为什么需要跨包能力，再核对直接依赖与传递路径。可用以下命令导出全部平台的生产依赖图，箭头从调用包指向被导入包。Graphviz 渲染为可选步骤。

```sh
go test -count=1 ./internal/architecture -args -architecture.dot="$PWD/mote-deps.dot"
dot -Tsvg mote-deps.dot -o mote-deps.svg
```

## 事件信封契约

编译基线见 [go.mod](../go.mod)，完整 Go 契约见 [protocol.go](../internal/protocol/protocol.go)。一次常规轮次以 `turn_start` 开始，经 `text_delta`、`thinking_delta`、`approval_required`/`approval_resolved`、`ask_required`/`ask_resolved`、`tool_call_start`/`tool_output_delta`/`tool_call_result`、`plan_updated`、`usage` 等事件，以 `done` 结束。工具风险级别为 `read`、`write`、`exec`。

- HTTP/SSE/WS 与 JSON-RPC 传输层按会话分配递增 `seq` 并支持持久化事件重放；TUI、headless、ACP 直接消费引擎事件。
- `turn_start.payload.user_message_id` 预留用户消息 ID；插件 `user_prompt` 钩子拒绝时该消息不落库。
- `queue_update` 始终带 `promoted_id`（常规变更为空串，HTTP 持久化队列晋升时为新轮次 `turn_id`）；快照不可用时为 `resync_required: true`。
- 实时 `audit` 事件仅由 JSON-RPC 推送；HTTP 通过 `GET /api/v1/audit` 查询。

以下 JSON 示例由 `go test ./internal/protocol` 直接解析校验：

```json
{"seq":7,"id":"event-7","session_id":"s1","turn_id":"t1","timestamp":"2026-12-12T00:00:00Z","type":"text_delta","payload":{"text":"报告已生成"}}
```

## 相关文档

- 对外集成接口（HTTP/SSE/WS、文件、探针、RPC/ACP、SDK、多租户网关）：[web-api.md](web-api.md)
- 踩坑与安全/恢复不变量：[pitfalls.md](pitfalls.md)
- TUI 活动展示与两级展开规范：[tui-activity-spec.md](tui-activity-spec.md)
- `/goal` 自主目标与上下文恢复规范：[goal-and-recovery-spec.md](goal-and-recovery-spec.md)
