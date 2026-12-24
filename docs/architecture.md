# Mote 双模 Agent 架构与能力清单

面向两个工作场景。Coding 用户要能读仓库、局部修改、运行验证、查看差异并回退。Cloud Web 用户要能上传业务材料、调研、分析、生成可验证的文档，在断线后取回结果。两者共享执行循环、模型、审批、追踪与会话。`mote serve` 的部署边界为**一个实例、一个受信任工作区**；多租户控制面由独立[网关](gateway.md)承担，每个工作区调度独立 worker。

## 实际架构

| 层 | 位置 | 职责 |
|---|---|---|
| 入口 | cmd/mote、cmd/mote-server、internal/cli、internal/transport | TUI、headless、ACP、JSON-RPC、HTTP、SSE、同源 WebSocket 和嵌入式 Web Terminal |
| 嵌入 | pkg/mote、sdk/python、sdk/typescript | Go SDK；Python 同步/异步 HTTP、子进程 RPC 与网关客户端；TypeScript HTTP/SSE、JSON-RPC 与网关客户端 |
| 组装 | internal/core/runtime | 解析配置、装配工具和扩展、管理模型、子 Agent 与共享运行环境 |
| 执行 | internal/core/engine、internal/llm | 多步调用、策略判断、审批、上下文、追踪与回退 |
| 能力 | internal/tools、internal/memory、internal/mcp、internal/plugins、internal/skills、internal/runtimeenv | 本地工具、跨会话个人记忆、远程工具、MoeJS 扩展、内置与外部技能、共享 Python/Node 运行环境与工具目录解析 |
| 边界与存储 | internal/security、internal/sandbox、internal/store | 工作区信任、子进程沙箱、审计、内存或 SQLite |
| 平台控制面（可选） | platform/gateway、cmd/mote-gateway | 独立多租户网关：登录/RBAC、会话归属、配额、SSE/审批代理、本地对象存储与签名 URL、每工作区 Docker 容器/卷运行器 |

编译基线见 [go.mod](../go.mod)。[事件与数据结构](../internal/protocol/protocol.go)定义 Go 契约。一次常规轮次由 `turn_start` 开始，可发出 `text_delta`、`approval_required`、`approval_resolved`、`tool_call_start`、`tool_call_result` 和 `usage`，以 `done` 结束。工具风险为 `read`、`write` 和 `exec`。HTTP/SSE/WS 与 JSON-RPC 传输层为会话分配递增的 seq 并支持持久化事件重放；TUI、headless 和 ACP 直接消费引擎事件，不提供同等的会话内重放。`turn_start` 负载包含 `user_message_id`：它是本轮用户消息在历史中的 ID，插件 `user_prompt` 钩子拒绝或写入失败时该消息不会落库。`queue_update` 快照始终包含 `promoted_id`：常规更新为空串，HTTP 持久化排队轮次晋升时为新轮次 `turn_id`（与队列项 ID 相同）；快照不可用时负载为 `resync_required: true`。旧客户端可忽略这些新增字段。下例是序列化后的文本增量。

```json
{"seq":7,"id":"event-7","session_id":"s1","turn_id":"t1","timestamp":"2026-12-12T00:00:00Z","type":"text_delta","payload":{"text":"报告已生成"}}
```

[Web 接口与部署说明](web-api.md#会话与轮次)列出了查询、取消及重连契约。异步请求使用 wait=false。重启后可查已保存的状态，未写入终态的任务显示 interrupted。实时 `audit` 事件目前由 JSON-RPC 推送；HTTP/Web 通过 `GET /api/v1/audit` 查询审计记录。

## 分层与依赖规则

依赖只向下流动，并由 [架构导入测试](../internal/architecture/dependencies_test.go) 在 `go test ./...` 中守护。新增包或依赖需要显式更新策略，而不是绕过边界。

| 层级 | 包 | 允许依赖与约束 |
|---|---|---|
| Provider | `internal/llm` | 仅 `internal/config`、`internal/protocol`。不认识引擎、工具、存储或任何传输面。 |
| 协议与配置 | `internal/protocol`、`internal/config` | 叶子包，不导入其他内部包。 |
| 执行引擎 | `internal/core/engine` | `config`、`llm`、`protocol`、`security`、`store`、`tools`、`workspace`（及 `plugins` 契约）；不得导入 `core/runtime`、具体工具子包、transport 或 CLI。 |
| 组装运行时 | `internal/core/runtime` | 负责装配引擎、工具、MCP、插件、技能与共享运行环境；不得导入 `internal/transport`、`internal/cli`、`cmd` 或 `platform`。 |
| 能力叶子 | `internal/tools`、`internal/tools/*`、`internal/memory`、`internal/mcp`、`internal/plugins`、`internal/skills`、`internal/runtimeenv` | 只依赖更低层库；`internal/runtimeenv` 不导入其他内部包，`internal/memory` 仅依赖 `config`、`protocol`、`tools`，`internal/skills` 内嵌 `builtin/` 文档技能；`internal/tools/*` 不得导入 `internal/core`、`internal/transport`、`internal/cli`、`internal/mcp`、`internal/plugins`、`platform`、`pkg` 或 `cmd`。 |
| 传输面 | `internal/transport/{tui,headless,acp,rpc,httpapi}` | 每个入口有显式允许列表；传输互为平级，不得互相导入，也不得导入 `internal/cli`。TUI 通过运行时与共享库访问能力，不再直接引用 `internal/tools/coding`。 |
| 组合根 | `internal/cli`、`cmd/mote*` | `internal/cli` 是编码 CLI 唯一组合根，组装传输层与运行时；只有 `cmd/mote` 与 `cmd/mote-server` 可以导入它。 |
| 公开 SDK | `pkg/mote` | 只依赖 `core/engine`、`core/runtime`、`llm`、`mcp`、`protocol`、`tools`；不得被内部包导入。 |
| 独立控制面 | `platform/gateway`、`cmd/mote-gateway` | 多租户网关与内核分离，不导入 `internal/core`、`internal/transport`、`internal/cli` 或工具包；只允许共享 `internal/protocol`。 |

Python 与 TypeScript SDK 位于仓库的 `sdk/` 目录，通过公开的 HTTP / SSE、JSON-RPC 与网关协议接入，不链接 Go 内部实现；跨客户端契约测试覆盖轮次、审批、提问、队列、文件、错误与重连语义。

## 一轮请求如何执行

1. CLI、TUI、编辑器或 Web 将输入绑定到工作区和会话。HTTP 客户端可在会话忙时选择插话、排队或拒绝。
2. 运行时组装模型、工具和权限。引擎循环处理模型输出，在工具执行前检查策略和审批。只读调用可并行，写操作顺序执行。
3. 内置文件工具记录快照。独立工作树中的修改先由父会话审查，合并后才进入父会话的回退记录。外部命令和 MCP 的副作用需要单独核对。
4. Web 客户端按会话游标接收事件。断线后可续传并查询当前状态。任务已开始但进程中断时，先核对已执行的操作，再决定是否重试。

## 当前能力

| 领域 | 当前可用 |
|---|---|
| Coding | 读写、搜索、Git、多文件补丁、`FileStateCache` 先读后改与外部修改检测、按文件或代码块撤销、带冲突检测的回退、`/goal` 长程多轮自主目标与验收门、持久输入历史与外部编辑器、冻结 transcript 阅读态、`/settings`、TUI 活动分组（`✧`/`✦` 思考摘要、9 类工具分组、并行进度与子代理树、重轮次 `≥ 8` 行自动收起与两级鼠标点击钻取）与统一底部状态栏（模式 / 模型 / 目录与分支 / 目标·后台·子代理徽标 / 上下文占比与 token 用量，窄屏渐进降级）。内置编辑每个文件限 8 MiB |
| 命令 | 前台输出事件、后台交互管道、Unix PTY、分页日志、超时和退出状态 |
| 调度 | 异步执行、同会话 FIFO 队列（revision、编辑 / 撤回 / 清空、晋升 `promoted_id`）、统一提交决策 `SubmitInput`、幂等键、`turn_start.user_message_id`、持久化重放、未领取任务恢复 |
| 隔离 | 本地文件工具、macOS/Linux 默认要求 OS 子进程沙箱、Windows 明确不提供原生沙箱、[子代理工作树审查与合并](tui-commands.md#后台代理协作)、外部域名 allow/deny、不可信输出后的执行/出口审批（`web_fetch` 按 origin 授权、`web_search` 与 `browser` 只读动作免重复弹窗同时维持污点标记） |
| 环境 | [共享运行环境](configuration.md#运行参数)：后台准备 Python 虚拟环境（`uv venv` 或 `python3 -m venv`，预装 PDF / Office / 数据处理 / 绘图库）与 Node npm 前缀（`docx`、`pptxgenjs`、`xlsx`），进程锁与失败退避；Python 安装后与缓存命中均以隔离解释器校验模块可发现，Node 仅在宿主具备 `node` 与 `npm` 时准备并校验包清单；注入 `PATH`、`NODE_PATH` 与缓存目录，沙箱只读挂载环境目录且仅 `runtime/cache` 可写；`MOTE_TOOLS_DIR` 指向随应用分发的 `rg`、`fd`、`agent-browser` 并在沙箱只读挂载 |
| 办公 | 网页搜索、轮次级并发缓存 `web_fetch`、外部 agent-browser（持久 Chrome Profile `--restore`、跨 Runtime 任务标签页隔离、原生 `observe="auto"`、SOP 录制、交互式 `action="handoff"` 人工接管、截图/下载产物交付）、跨会话个人记忆 `memory`（`memories.json` + `<personal_memory>`）与 `search_sessions`、内置 `pdf` / `docx` / `xlsx` / `pptx` 技能（含只读解析脚本）、[CSV、XLSX、PDF 分析](../examples/office/analysis.md)、可选[办公生成 MCP](../examples/office/server.py) 生成 DOCX、PPTX、PNG 图表和带公式图表的 XLSX 月结报告 |
| Web | 会话、审批、纠偏、重连、可选文件栏、上传、挂载文件注册、文本预览、按 ID 下载不可变产物；`GET /api/v1/skills` 每次请求重新发现技能并刷新生成的技能摘要与系统提示；独立网关提供多租户/角色、签名直传下载、产物归档与 Docker 工作区隔离 |
| 内核 | 多步循环、取消保留已流式输出文本、Steer、`GoalRunner` 自主外循环（验收门 + 抗压缩 `[Active Goal Ledger]` 注入 + 无进展熔断 + 预算护栏）、三级渐进 413 上下文溢出恢复（`overflow_prune_retry` → `overflow_compact_retry` → `overflow_compact_halved_retry`）、输出截断续写与默认 `max_output_tokens_boost=8192`、截断工具参数自愈（`truncated_tool_args_retry`）、语义震荡/死循环守卫（`semantic_loop_nudge`）、结构化自动压缩（熔断、checkpoint 重注、保留当前任务与最近完整 exchange）、Unicode token 估算与 Provider 校准、稳定 System / 工具前缀与缓存观测、工具结果预算与持久化替换、子 Agent、审批 provenance；系统提示由工具元数据生成 `<tools>` / `<tool_rules>`，项目指令、个人记忆、技能目录与 `<runtime_environment>` 使用独立标签区段，并在重载、技能刷新与指令更新后重建；`tool_search` 激活按会话保持且受会话 / 轮次工具过滤约束 |
| 扩展 | SKILL.md（内置技能物化到 `<data_dir>/builtin-skills/<version>`，用户 / 工作区 / 配置目录同名覆盖，支持 `disabled_skills` 禁用；`<available_skills>` 目录含使用策略、XML 转义、名称排序与 16 KiB 预算）、资源读取、MCP 延迟工具与远程 OAuth 2.1（按工作区保存凭据、PKCE、续期与撤销）、JS/TS 工具与钩子、插件冲突检测及重载失败保留旧版 |

## 验证范围

[Python SDK 回归](../sdk/python/tests/test_http.py)与 [网关客户端回归](../sdk/python/tests/test_gateway.py)验证并发轮次、审批、提问、队列、取消、文件上传、重启下载与签名对象流程；[TypeScript SDK 回归](../sdk/typescript/test/http.test.ts)覆盖 HTTP/SSE、RPC、网关与 SSE 解析；[架构导入测试](../internal/architecture/dependencies_test.go)校验 Provider、Runtime、能力、传输面、CLI 与独立控制面的依赖边界。[引擎回归](../internal/core/engine/engine_test.go)以确定性模型连续执行 30 次工具调用，跨多次压缩验证任务、调用 ID 和结果；[目标恢复测试](../internal/core/engine/goal_recovery_test.go)与[目标循环测试](../internal/core/runtime/goal_test.go)覆盖三级 413 溢出恢复、截断工具参数自愈、语义震荡守卫与 `/goal` 验收门；[个人记忆测试](../internal/memory/memory_test.go)覆盖去重、凭据拦截与提示词格式化。[工作树测试](../internal/core/runtime/worktree_test.go)覆盖父目录未提交修改与并行合并冲突。[共享运行环境测试](../internal/runtimeenv/runtimeenv_test.go)与[沙箱环境测试](../internal/sandbox/runtime_env_test.go)覆盖 `PATH` / `NODE_PATH` 注入、进程锁、禁用开关、损坏环境探测与缓存可写；[内置技能测试](../internal/skills/builtin_test.go)覆盖物化、发现与资源读取；[提示词契约测试](../internal/core/runtime/contracts_test.go)、[工具指南测试](../internal/core/runtime/toolguide_test.go)与[工具过滤 Schema 测试](../internal/core/engine/tool_filter_test.go)覆盖生成式工具指南、技能目录策略、`rg`/`fd` 提示、会话级 `tool_search` 激活与自定义允许列表；[队列重连测试](../internal/transport/httpapi/queue_test.go)覆盖 `promoted_id` 与 `user_message_id`；[TUI 状态栏测试](../internal/transport/tui/statusline_test.go)与[TUI 活动渲染测试](../internal/transport/tui/transcript_render_test.go)覆盖状态栏降级、活动分组、重轮次自动收起与两级点击钻取。[网关回归](../platform/gateway/gateway_test.go)用假 worker 覆盖跨租户/跨账号拒绝、RBAC、配额、SSE/审批与签名对象流程；[运行器测试](../platform/gateway/runner_test.go)验证容器隔离参数与快照命令。真实容器的端到端、出口网络策略、对象存储后端与压力测试仍待验收。

## 开发约定

每批 Go 修改执行 `go build ./...`、`go vet ./...`、`go test ./...`、`go test -race ./...` 和 [CI](../.github/workflows/ci.yml) 的格式、Lint 与相关 SDK 检查。变更公开契约时核对所有客户端。优先补能捕获业务失败的测试。完成项附真实证据，保持未验收事项可见。

历史验收见[工程记录](engineering-history.md)，开放工程问题见 [开发路线图](runtime-roadmap.md)。
