# Mote 对外集成契约（HTTP / SSE / WS / RPC / SDK / Gateway）

本文档面向所有外部宿主与云端集成方（如 `mote-cloud`、`mote-bench`、自建后端与 SDK 使用方）。文中所有 `METHOD /api/v1/...` 路由均由 [docs_test.go](../internal/transport/httpapi/docs_test.go) 自动校验路由存在性与 Bearer 鉴权。

---

## 1. 宿主启动、认证与环境变量

`mote serve` 的安全边界为**一个实例、一个受信任工作区**。同一实例下所有会话共享工作目录、SQLite 与默认配置；单个 Bearer 令牌可访问该实例的全部会话与模式设置。需要多租户、RBAC 与对象存储隔离时，请在前面部署多租户控制面（见第 8 节）。

```sh
mote serve --host 127.0.0.1 --port 4096 --workspace /srv/work
# 独立服务二进制：go build -o bin/mote-server ./cmd/mote-server
```

常用启动参数：
- `--host`、`--port`（`0` 自动选空闲端口）、`--token`（非回环地址未指定时自动生成且普通日志不打印令牌）。
- `--files`：开启认证上传、挂载文件注册与产物发布/下载。
- `--no-web`：关闭嵌入式 Web Terminal，仅暴露 API。
- `--print-ready`：监听成功后向 stdout 输出单行 JSON（`type=ready`、`protocol_version`、`version`、`url`、`workspace`、`pid`；仅自动生成令牌时附带 `token`），随后 stdout 保持静默，供宿主进程编排握手。
- `--exit-on-stdin-close`：stdin 收到 EOF 时优雅退出，防止孤儿 worker 进程。

常用宿主环境变量（完整配置字段与默认值见 [config.example.json](../config.example.json) 与 [config.go](../internal/config/config.go)）：

| 变量 | 说明 |
|---|---|
| `MOTE_SERVE_TOKEN` | `mote serve` 固定 Bearer 令牌（优先级低于 `--token`）。 |
| `MOTE_CONFIG_DIR` | 配置目录，默认 `~/.config/mote`（`config.json`、`credentials.json`、`memories.json`、用户技能/插件）。 |
| `MOTE_DATA_DIR` | 数据目录，默认 `~/.local/share/mote`（SQLite、产物、`builtin-skills/`、`runtime/`、`mcp-oauth/`）。 |
| `MOTE_RUNTIME_ENV_DIR` | 共享 Python/Node 运行环境根目录，默认 `<data_dir>/runtime`（容器镜像可预热或挂载持久化卷）。 |
| `MOTE_DISABLE_RUNTIME_ENV` | 非空时关闭托管运行环境自动准备（仍复用已有环境）。 |
| `MOTE_TOOLS_DIR` | 随宿主分发的附加工具目录（`rg`、`fd`、`agent-browser`），自动注入 `PATH` 并在沙箱只读挂载。 |
| `MOTE_GATEWAY_SIGNING_KEY` | `mote-gateway` 签名 URL 的 HMAC 密钥（未设置时重启会失效旧签名 URL）。 |

最小调用示例（需已设置 `MOTE_SERVE_TOKEN`）：

```sh
api=http://127.0.0.1:4096/api/v1
auth="Authorization: Bearer $MOTE_SERVE_TOKEN"
sid=$(curl -fsS -H "$auth" -H 'Content-Type: application/json' \
  -d '{"title":"Demo"}' "$api/sessions" | jq -er .id)
curl -fsS -H "$auth" -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: demo-1' -d '{"prompt":"请回复 OK","wait":false}' \
  "$api/sessions/$sid/prompt"
curl -fsS -H "$auth" "$api/sessions/$sid/state"
```

---

## 2. 会话与轮次 API

| 接口 | 契约 |
|---|---|
| `POST /api/v1/sessions`、`GET /api/v1/sessions` | 创建或列出会话（最多 100 条，含子代理会话）。 |
| `POST /api/v1/sessions/{id}/cancel` | 取消当前轮次；已排队的后续请求保留。 |
| `GET /api/v1/pending` | 列出当前实例所有待审批与待回答事项（含后台子代理，附工作区、来源会话、父会话与过期时间）。 |
| `POST /api/v1/approvals/{id}` | 提交 `{"approved":true,"always_allow":false}`；过期或重复返回 409。 |
| `POST /api/v1/asks/{id}` | 提交 `{"answer":"答复内容"}`；过期或重复返回 409。 |
| `POST /api/v1/sessions/{id}/prompt` | `wait: false` 返回 `202` 与 `trace.turn_id`，执行与 HTTP 连接生命周期解耦。支持 `queue_mode`（`reject`/`enqueue`/`steer`）、`output_schema` 与 `Idempotency-Key`。 |
| `GET /api/v1/sessions/{id}/queue` | 返回 `revision`、`steering` 与 `followup`；排队轮次的 `item.id` 即 `trace.turn_id`。 |
| `PATCH /api/v1/sessions/{id}/queue/{itemID}` | 编辑排队项的 `text`/`images`（steer 仅文本）；`expected_revision`（含显式 `0`）冲突返回 409。 |
| `DELETE /api/v1/sessions/{id}/queue/{itemID}` | 撤回待执行项并递增 `revision`。 |
| `POST /api/v1/sessions/{id}/queue/clear` | 清空待执行项并递增 `revision`（撤回轮次记 `stop_reason=cancelled`）。 |
| `GET /api/v1/sessions/{id}/runs/{turnID}` | 查询轮次状态与终态原因；异常中断记 `interrupted`。 |
| `POST /api/v1/sessions/{id}/runs/{turnID}/retry` | 租约过期并归档后显式重试已中断轮次（需新 `Idempotency-Key`，返回 202）。 |
| `GET /api/v1/sessions/{id}/state` | 返回 `busy`、`active_turn_id`、`last_seq`、待审批、待回答与最近运行摘要。 |
| `GET /api/v1/sessions/{id}/events` | SSE 事件流，支持 `Last-Event-ID` 断点续传。 |
| `POST /api/v1/sessions/{id}/ws-ticket`、`GET /api/v1/sessions/{id}/ws` | 签发 30s 一次性 WS 票据；同源 WS 支持 `last_seq` 重放，游标失效返回 `resync_required`。 |
| `DELETE /api/v1/sessions/{id}` | 空闲返回 204，忙时返回 409；加 `?purge_files=true` 同步清理内容未变的托管上传。 |
| `POST /api/v1/model`、`POST /api/v1/mode` | 按 `session_id` 设置模型或模式，不影响其他会话或已开始的轮次。 |
| `GET /api/v1/sessions/{id}/messages`、`GET /api/v1/sessions/{id}/traces` | 查询当前分支消息与最近轮次追踪。 |
| `POST /api/v1/sessions/{id}/steer`、`POST /api/v1/sessions/{id}/compact`、`POST /api/v1/sessions/{id}/fork`、`POST /api/v1/sessions/{id}/rewind` | 插话、压缩上下文、fork 分支与回退文件快照。 |

---

## 3. 排队、重试与重连契约

- **`queue_mode`**：默认 `reject`（忙时 409）；`enqueue`（配 `wait:false`）按 FIFO 持久排队，取消当前轮次不取消后续排队项；`steer` 仅接受文本（空闲直接启动 202，忙时在下一步边界注入 200 `outcome=steered`，取消中 409）。
- **乐观消息晋升与去重**：`queue_update` 始终携带 `promoted_id`（普通变更为 `""`，持久排队晋升时为新轮次 `turn_id`），随后 `turn_start` 携带 `user_message_id`。插件 `user_prompt` 钩子可在 `turn_start` 后拒单，客户端应以持久历史作为最终确认，收到 `resync_required: true` 时重新拉取 `/state` 与 `/messages`。
- **幂等与租约**：`Idempotency-Key` 同会话同内容复用 `turn_id`，内容不同返回 409。单实例 8 个执行槽；SQLite 持久队列领取后每 15s 续租（租约 60s），重启仅恢复未领取任务，已领取中断不自动重放。
- **重放缓冲与限流**：512 条内存热缓存 + 每会话约 8,192 条 SQLite 持久事件日志。JSON 上限 1 MiB、prompt 2 MiB；单实例 128 req/s（其中 prompt/retry/reload/compact 合计 12 req/s，超限 429）。

---

## 4. 宿主控制与扩展接口

| 接口 | 契约 |
|---|---|
| `GET /api/v1/capabilities` | 版本、工作区信任、provider/model/thinking、审批模式、沙箱状态与能力集（HTTP 不含 `audit.stream`）。 |
| `GET /api/v1/models` | 可选 provider/model 目录与指定 `session_id` 的有效模型（不暴露密钥）。 |
| `GET /api/v1/skills`、`GET /api/v1/mcp`、`GET /api/v1/plugins` | 列出技能（`/skills` 每次重新扫描并刷新提示词）、MCP 状态（含 `oauth`/`auth_required`）与插件。 |
| `GET /api/v1/doctor`、`GET /api/v1/audit`、`POST /api/v1/reload` | 诊断、安全审计查询与热重载 MCP/插件/技能/指令。 |
| `GET /api/v1/sessions/search` | 跨会话 SQLite 搜索（`?q=&limit=`）。 |
| `POST /api/v1/sessions/{id}/rename`、`POST /api/v1/sessions/{id}/effort`、`GET /api/v1/sessions/{id}/usage` | 重命名、会话级推理强度（`low|medium|high|max|off`）与累计用量。 |
| `GET /api/v1/sessions/{id}/changes`、`GET /api/v1/sessions/{id}/diff`、`POST /api/v1/sessions/{id}/rewind/preview`、`GET /api/v1/sessions/{id}/export` | 文件变更快照、diff 预览、无副作用回退预检与脱敏导出（`?format=markdown\|json`）。 |
| `POST /api/v1/sessions/{id}/followup` | 旧版 follow-up 入队（新客户端优先用 `prompt` 的 `queue_mode=enqueue`）。 |
| `GET /api/v1/sessions/{id}/agents`、`GET /api/v1/sessions/{id}/agents/{agentID}`、`GET /api/v1/sessions/{id}/agents/{agentID}/patch`、`POST /api/v1/sessions/{id}/agents/{agentID}/steer`、`POST /api/v1/sessions/{id}/agents/{agentID}/stop` | 子代理列表、报告读取（含工作树元数据）、隔离工作树补丁找回（跨重启保留）、纠正与停止。 |

---

## 5. 文件上传、挂载与产物（需 `--files`）

默认单文件上限 8 MiB、每会话输入+输出合计 32 个（可通过 `files.max_upload_bytes` 最高调至 1 GiB 与 `files.max_session_artifacts` 配置，`/api/v1/doctor` 返回生效值）。上传落在工作区独立 `mote-upload-*` 目录；`publish_artifact` 与浏览器 `screenshot`/`download` 自动发布产物快照。

| 接口 | 契约 |
|---|---|
| `POST /api/v1/sessions/{id}/uploads` | 查询参数 `?name=sales.csv`，请求体原始字节，201 返回输入记录与相对路径；只读模式拒绝。 |
| `POST /api/v1/sessions/{id}/uploads/register` | 注册只读挂载输入 `{"path":"inputs/sales.xlsx","sha256":"64位十六进制"}`（仅限 `inputs/` 直属普通文件）。 |
| `GET /api/v1/sessions/{id}/artifacts` | 列出输入与输出产物记录。 |
| `GET /api/v1/sessions/{id}/artifacts/{artifact}` | 下载快照字节，带 SHA-256 `ETag`。 |

删除会话传 `DELETE /api/v1/sessions/{id}?purge_files=true` 仅清理内容未变的托管上传，响应头 `Mote-Retained-Uploads` 报告跳过项数。办公文档 MCP 集成示例见 [examples/office/analysis.md](../examples/office/analysis.md)。

---

## 6. 探针、指标与请求关联

- **探针（免认证）**：`GET /healthz`（无正文进程存活）、`GET /health`（JSON `{"status":"ok","version":...}` 存活摘要）、`GET /readyz`（无正文就绪探针：未关闭、引擎就绪、SQLite 可连、工作区可读写临时文件、所有 `required=true` MCP 可列工具，未就绪 503）。
- **指标（仅配置令牌时注册，需 Bearer）**：`GET /metrics`，暴露 `mote_active_turns`、`mote_audit_failures_total`、`mote_queue_depth`、`mote_llm_request_duration_seconds`、`mote_llm_tokens_total`、`mote_tool_calls_total`。
- **请求关联**：透传合法 `X-Request-ID`（1–128 字符，命中脱敏规则则重生）到响应头与 stderr JSON 轮次日志（`request_id`/`session_id`/`turn_id`）。

---

## 7. SDK 与子进程集成（Go / Python / TypeScript / RPC / ACP）

所有客户端共享同一事件、审批与错误契约，SDK 版本随 Mote 同步发布（由 `scripts/release.sh` 统一维护）：

| 方式 | 入口 | 适用场景 |
|---|---|---|
| Go 进程内嵌入 | [pkg/mote/sdk.go](../pkg/mote/sdk.go)（测试见 [sdk_test.go](../pkg/mote/sdk_test.go)） | Go 服务直接嵌入 Runtime（含 `RunStructured`、上传/产物需 `EnableFiles`） |
| Python SDK | [sdk/python/README.md](../sdk/python/README.md)（`MoteHTTPClient`、`AsyncMoteHTTPClient`、`MoteSubprocessClient`、`MoteGatewayClient`） | Python 后端、Worker、异步任务或子进程嵌入 |
| TypeScript SDK | [sdk/typescript/README.md](../sdk/typescript/README.md)（`MoteClient`、`MoteRpcClient`、`MoteGatewayClient`） | Node 20+ / 浏览器 / Edge / `mote-cloud` 等 TS 宿主 |
| 双向 JSON-RPC 2.0 | `mote rpc`（stdio） | 进程内嵌入智能体、自定义审批/提问回调、实时 `audit` 事件流 |
| 编辑器协议 | `mote acp`（stdio） | 编辑器集成（完整 ACP v1，含 `loadSession`、`embeddedContext`、`image`、配置选项、历史回放与客户端 `fs/*`/`terminal/*` 能力封装；预留 v2 扩展位，高版本客户端协商回退至 v1） |

关键客户端约定：
- 回调安全默认：未提供 `on_approval` 或回调抛异常时客户端必须**安全拒绝审批**，避免服务端永久挂起。
- 取消与断线：高阶 `run()` 在 `AbortSignal`/取消时主动调用服务端 cancel；SSE 重连透传 `Last-Event-ID`，收到 `resync_required` 抛出 `MoteStreamError`。

---

## 8. 多租户控制面参考（`mote-gateway`）

当外部平台需要把互不信任的用户/租户放到同一入口时，参考独立控制面 `platform/gateway`（`cmd/mote-gateway`），其核心隔离边界如下：

- **身份与归属**：PBKDF2-SHA256 密码哈希 + Bearer / HttpOnly `SameSite=Strict` Cookie；角色 `viewer < member < admin < owner`。所有会话读写接口校验**租户成员关系 + 会话创建者归属**（跨租户 403、同工作区访问他人会话 404）；Worker Bearer 令牌永不下发浏览器。
- **独占会话创建与配额**：网关向 worker 创建会话必带 `If-None-Match: *` 并校验 `Mote-Session-Created: true`；工作区默认配额 `max_sessions=50`、`max_storage_bytes=512 MiB`、`max_daily_prompts=500`、`max_upload_bytes=50 MiB`。
- **签名对象存储与容器隔离**：三步签名上传（`uploads/init` → 签名 `PUT /api/object-upload/{token}` 校验大小与 SHA-256 → `complete` 转发 worker）与短期签名下载，签名 URL 不带 Bearer；`DockerRunner` 为每工作区分配独立容器与命名卷（`--cap-drop ALL`、`--read-only`、`no-new-privileges`、回环端口、CPU/内存/PID 限额与无网 `tar` 快照）。
- **核心路由前缀**：`/api/auth/{register,login,logout,me}`、`/api/tenants/{tid}/{members,workspaces}`、`/api/workspaces/{wid}/{usage,sessions,approvals,asks,files}`（实现与回归见 [gateway_test.go](../platform/gateway/gateway_test.go) 与 [runner_test.go](../platform/gateway/runner_test.go)）。

## 自主目标与定时任务

以下路由使用现有 bearer 认证，只面向已创建的父会话。

| 路由 | 行为 |
|---|---|
| `POST /api/v1/sessions/{id}/goal` | 请求体 `{"goal":"修复测试","verify":"auto","max_cycles":4,"max_cost_usd":2}`，仅 goal 必填。返回 202 和 run_id、goal_id。会话忙时返回 409。 |
| `GET /api/v1/sessions/{id}/goal` | 获取最近一次目标状态。进程中断的 SQLite 检查点标为 interrupted，不自动重放。 |
| `GET /api/v1/sessions/{id}/goal/recovery` | 只读核对最近目标检查点与当前工作区现场（HEAD 变更、未提交文件、剩余预算与外部副作用提示），不自动重放。 |
| `POST /api/v1/sessions/{id}/goal/stop` | 取消目标并返回 stopped。 |
| `POST /api/v1/sessions/{id}/schedules` | SQLite 模式下创建任务（每会话上限 64 项，超限返回 400）。给出 prompt 和 RFC3339 格式的 at，或用 watch 指定工作区相对文件路径。可选 every_sec 为 60 到 31536000。 |
| `GET /api/v1/sessions/{id}/schedules` | 按下一次检查时间列出最多 256 项。 |
| `DELETE /api/v1/sessions/{id}/schedules/{task}` | 删除未来触发，已入队的轮次单独取消。 |

服务运行时每三秒轮询到期任务。watch 依据文件修改时间和大小检测变化。一起提供 at 和 watch 时从 at 开始检查。默认只触发一次。周期任务从实际投递时间计算下次触发，停机期间错过的多次运行合并为一次。投递复用持久化 prompt 队列和幂等键。会话审批仍通过现有事件流处理。

JSON-RPC 支持同步 `goal.run`（session_id、goal、verify、max_cycles）、`goal.status` 和 `goal.stop`。HTTP 客户端使用 Python 的 start_goal、goal_status、stop_goal 或 TypeScript 的 startGoal、goalStatus、stopGoal。RPC 客户端使用 run_goal 或 runGoal。Go Agent 提供 RunGoal、GoalStatus 和 StopGoal。
