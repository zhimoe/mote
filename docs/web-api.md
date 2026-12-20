# Web Terminal 与 HTTP API

## 启动和认证

默认在本机运行 `mote serve --port 4096`，浏览器打开 http://127.0.0.1:4096 。非回环地址未指定令牌时会生成临时令牌，日志不显示令牌值。通过 `MOTE_SERVE_TOKEN`、`server.bearer_token` 或 `--token` 配置固定令牌。每个实例只服务一个受信任工作区，令牌持有者可操作全部会话。需要多租户、RBAC 与对象存储时使用独立[多租户网关](gateway.md)，不要把同一实例的会话分给互不信任的用户。详见[部署边界](configuration.md#部署边界)。

`mote serve` 常用参数：`--host`、`--port`（`0` 选择临时端口）、`--token`、`--files`、`--no-web`、`--print-ready`、`--exit-on-stdin-close`。`--print-ready` 在监听成功后向 stdout 输出单行 JSON：`type=ready`、`protocol_version`、`version`、`url`、`workspace`、`pid`；仅当令牌为自动生成时附加 `token` 字段，后续 stdout 保持静默。普通启动日志即使自动生成令牌也不打印令牌值。`--exit-on-stdin-close` 在 stdin 读到 EOF 时优雅关闭。

下面的命令假设服务端和当前终端已经设置同一个 `MOTE_SERVE_TOKEN`。需要 `curl` 和 `jq`。先创建会话，再提交一轮异步请求并查状态。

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

## 会话与轮次

| 接口 | 契约 |
|---|---|
| `POST /api/v1/sessions`、`GET /api/v1/sessions` | 创建或列出会话。创建响应中的 `id` 用于后续路径。 |
| `POST /api/v1/sessions/{id}/cancel` | 取消当前轮次。已排队的后续请求保留。 |
| `POST /api/v1/approvals/{id}` | 使用审批 ID，提交 `{"approved":true,"always_allow":false}`。 |
| `POST /api/v1/asks/{id}` | 使用提问 ID，提交 `{"answer":"答复内容"}`。 |
| `POST /api/v1/sessions/{id}/prompt` | `wait: false` 返回 `202` 和 `trace.turn_id`。引擎工作与 HTTP 请求或 WebSocket 连接的结束解耦。运行记录写入成功后才接受任务，可以用现有 `/cancel` 取消。 |
| `GET /api/v1/sessions/{id}/queue` | 返回 `revision`、steering 和 followup；每项带 `created_at`。排队轮次的 item.id 即 trace.turn_id。 |
| `PATCH /api/v1/sessions/{id}/queue/{itemID}` | 编辑排队项的 `text` / `images`（steer 仅文本）；可携带 `expected_revision`（显式 0 也参与比较），与当前 revision 不一致或并发修改冲突时返回 409，重新读取后再编辑。成功返回更新项和 `revision`，并发布 `queue_update`。 |
| `DELETE /api/v1/sessions/{id}/queue/{itemID}` | 撤回待执行项，返回 removed 并递增 revision。已开始的轮次使用 /cancel。 |
| `POST /api/v1/sessions/{id}/queue/clear` | 清空待执行项并递增 revision。撤回的排队轮次记为 finished，stop_reason 为 cancelled。 |
| `POST /api/v1/sessions/{id}/runs/{turnID}/retry` | SQLite 租约过期并归档后可显式重试，需新 Idempotency-Key。返回 202 和新的 trace.turn_id。 |
| `GET /api/v1/sessions/{id}/runs/{turnID}` | 查询接受时间、运行状态和已记录的终止原因。正常关闭时取消活动轮次并等待写入终态。默认 SQLite 在进程重启后仍可查询。上一实例中未记录终态的轮次显示 `interrupted`，后续可以由用户发起新轮次。 |
| `GET /api/v1/sessions/{id}/state` | 返回 `busy`、`active_turn_id`、`last_seq`、待审批、待回答，以及最新运行记录和已持久化的轮次摘要。 |
| `GET /api/v1/sessions/{id}/events` | SSE 使用 `Last-Event-ID` 续传。服务端按实际发布顺序分配每个会话的游标，覆盖提问和计划等事件。 |
| `GET /api/v1/sessions/{id}/ws` | 同源连接可以传入 `last_seq`。服务先重放缓冲内事件，再发送 `session_state` 和实时事件。游标失效时收到 `resync_required`。嵌入式 Web Terminal 通过 `POST /api/v1/sessions/{id}/ws-ticket` 取得 30 秒内有效的单次连接凭证。 |
| `DELETE /api/v1/sessions/{id}` | 空闲会话删除成功返回 204，运行中返回 409。默认保留磁盘文件。托管上传清理见下文 `purge_files`。 |
| `POST /api/v1/model` 和 `POST /api/v1/mode` | JSON 中指定已有 session_id，分别配置 provider/model 或 mode。已开始的轮次保留原设置。 |
| `GET /api/v1/sessions/{id}/messages`、`/traces`、`/runs/{turnID}` | 查询分支消息、最近轮次追踪和指定轮次运行状态；`/runs/{turnID}/retry` 可重试已中断轮次。 |
| `POST /api/v1/sessions/{id}/steer`、`/compact`、`/fork`、`/rewind` | 插话、压缩上下文、fork 分支和回退到指定消息，行为与 TUI 同名操作一致。 |

HTTP 会话列表最多返回 100 条并包含子代理会话；JSON-RPC `session.list` 默认排除子代理并支持 `limit` 与 `include_subagents`。实时 `audit` 事件只由 JSON-RPC 推送；HTTP 使用 `GET /api/v1/audit` 查询，因此 HTTP `/api/v1/capabilities` 不包含 `audit.stream`，JSON-RPC `capabilities` 包含。模型、推理强度、禁用工具、计划草稿和子代理授权范围按会话持久化并在重启后恢复，互不串用；凭据缺失时历史仍可读取，新轮次返回明确的缺少密钥错误。

## 排队、重试与重连

HTTP prompt 的 queue_mode 默认 reject，忙时返回 409。传 `{"prompt":"整理结论","queue_mode":"enqueue","wait":false}` 时，空闲立即启动，忙时返回 202 并保存 queued 轮次。按入队顺序执行，出队时采用当时的模型和权限设置。取消当前轮次不会取消后续显式排队项。queue_mode 为 steer 时只接受文本，不支持 wait=true、图片、Schema 和幂等键：空闲时启动轮次（返回 202，与 `POST /steer` 一致），运行时在下一安全步骤边界注入（返回 200 与 `outcome=steered`），取消中返回 409。旧版 /followup 仍在上一轮成功后消费（会话型 follow-up 队列在失败/取消后保留但不自动运行）。所有队列变更递增会话 `revision` 并由 `queue_update` 事件携带完整 `revision` / `steering` / `followup`。`queue_update` 快照始终包含 `promoted_id`：普通变更为空串；HTTP 持久化排队轮次晋升启动时，该事件先以 `promoted_id` 为新轮次 `turn_id`（与队列项 ID 相同）发布，随后 `turn_start` 负载携带 `user_message_id` 作为将要写入历史的用户消息 ID。插件 `user_prompt` 钩子可在 `turn_start` 后拒绝输入，只有持久历史才能确认用户消息已写入，因此客户端应依据这两个 ID 将队列项与乐观消息升级为真实条目并按 ID 去重，历史到达后以服务端为准。快照不可用时 `queue_update` 负载为 `resync_required: true`；未知字段可被旧客户端忽略。JSON-RPC 的 `queue_update` 也使用同一默认空 `promoted_id` 负载，但其轮次消费路径独立。内嵌 Web 显式发送 enqueue。旧 WebSocket 客户端省略模式时保留忙时插话行为。

中断重试会在当前会话新开一轮，使用原始提示词、图片和 Schema。请先核对已经生效的写操作。原轮次保留 interrupted，已领取的轮次不会自动重放。租约未过期、缺少原始请求或使用内存存储时返回 409。已中断请求在会话删除前保留于 SQLite，按敏感数据管理。

prompt 可带 `Idempotency-Key`。同会话同键重试复用 turn_id，内容不同返回 409。每个会话同时只执行一个任务，可显式排队，服务内有 8 个执行槽。SQLite 写入任务后才受理，Worker 领取后每 15 秒续租，租约 60 秒。重启后恢复未领取任务。已领取任务中断后不重放工具副作用，租约过期后清除占用。单个 SQLite 工作区只运行一个服务实例。

SSE 与 WebSocket 先查 512 条内存记录，较早游标从持久日志恢复，每会话约 8192 条。历史快照返回 last_seq 和 draft。待审批、提问以 session_state 为准，重复或过期回复返回 409。JSON 上限 1 MiB，prompt 为 2 MiB。单实例每秒最多 128 次请求或命令，其中 prompt、retry、reload 和 compact 合计 12 次。HTTP 超限返回 429。

prompt、turn.run 和 session/prompt 可带 output_schema，Go SDK 提供 RunStructured，Python run_turn 支持 output_schema。CLI 仍支持内联 Schema 或文件。引擎在首次验证失败后带错误信息纠正一次，最终答案通过校验后才输出。

## 宿主控制与扩展接口

以下接口与 JSON-RPC 宿主能力对应，均使用 Bearer Token 认证（`/healthz`、`/readyz` 与未启用认证的本机回环服务除外）：

| 接口 | 契约 |
|---|---|
| `GET /api/v1/capabilities` | 返回版本、工作区信任、provider/model/thinking、审批模式、沙箱状态、功能特性与限制。HTTP 面不声明 `audit.stream`；JSON-RPC `capabilities` 声明 `audit.stream`。 |
| `GET /api/v1/models?session_id=` | 返回可选择的 provider/model 目录与当前会话有效模型（不暴露密钥）；传入已有 session 时先恢复会话设置。 |
| `GET /api/v1/skills`、`GET /api/v1/mcp`、`GET /api/v1/plugins` | 列出技能目录、MCP 连接状态（含 `oauth`/`auth_required`）与插件信息。`/api/v1/skills` 每次请求重新扫描技能目录（含内置与用户 / 工作区技能）并刷新生成的技能摘要与系统提示；`/mcp` 与 `/plugins` 只返回当前状态。 |
| `GET /api/v1/doctor`、`GET /api/v1/audit`、`POST /api/v1/reload` | 运行诊断、查询审计记录与热重载 MCP/插件。 |
| `GET /api/v1/sessions/search?q=&limit=` | 跨会话 SQLite 搜索消息，返回命中会话、片段与时间。 |
| `POST /api/v1/sessions/{id}/rename` | 以 `{"title":"..."}` 或 `{"name":"..."}` 重命名会话。 |
| `POST /api/v1/sessions/{id}/effort` | 设置该会话推理强度 `{"level":"low|medium|high|max|off"}`，不影响其他会话或全局 profile。 |
| `GET /api/v1/sessions/{id}/usage` | 返回会话累计用量与轮次数。 |
| `GET /api/v1/sessions/{id}/changes?message_id=`、`GET /api/v1/sessions/{id}/diff?message_id=&max_preview_bytes=` | 查看回退点变更快照与限定长度的 diff 预览。 |
| `POST /api/v1/sessions/{id}/rewind/preview` | 以 `{"message_id":"..."}` 预检回退，不写文件。 |
| `GET /api/v1/sessions/{id}/export?format=markdown\|json` | 导出经脱敏的会话内容。 |
| `POST /api/v1/sessions/{id}/followup` | 旧版 follow-up 入队；新客户端优先使用 prompt 的 `queue_mode` 或队列接口。 |
| `GET /api/v1/sessions/{id}/queue`、`PATCH .../queue/{itemID}`、`DELETE .../queue/{itemID}`、`POST .../queue/clear` | 查看、编辑、撤回或清空待执行排队项；GET 与 `queue_update` 携带 revision。 |
| `GET /api/v1/sessions/{id}/agents`、`GET .../agents/{agentID}`、`POST .../agents/{agentID}/steer`、`POST .../agents/{agentID}/stop` | 列出子代理、读取报告、纠正或停止子代理。 |

## 文件与月结报告

文件路由默认关闭。通过环境注入固定 MOTE_SERVE_TOKEN，运行 `mote serve --files --workspace /srv/work`。HTTP 使用 Authorization Bearer，Web Terminal 可通过 URL 片段 #token=... 初始化，凭据留在该站点的浏览器本地存储。禁止将工作区给不同租户共用。持有服务令牌的用户能访问该实例下的所有会话和模式设置。

| 接口 | 契约 |
|---|---|
| POST /api/v1/sessions/{id}/uploads/register | JSON 示例 `{"path":"inputs/sales.xlsx","sha256":"完整的64位十六进制摘要"}`。仅支持 inputs 直属普通文件。返回 201 和输入记录。下载使用快照，工具读取挂载路径，平台须维持源文件不变。 |
| DELETE /api/v1/sessions/{id}?purge_files=true | 需启用认证文件服务。删除会话后仅清理内容未变的托管上传及其空目录。204 响应头 Mote-Retained-Uploads 记录跳过或清理失败的托管项数。保留挂载源文件和所有用户工作区输出。省略参数不清理磁盘。 |
| POST /api/v1/sessions/{id}/uploads?name=sales.csv | 会话需已存在。请求体为原始字节，文件名用 URL 编码。201 返回输入记录和相对路径。只读模式拒绝上传。 |
| GET /api/v1/sessions/{id}/artifacts | 返回 artifacts 数组。输入和输出默认每会话合计 32 个，单个默认最多 8 MiB。重复发布生成新 ID。 |
| GET /api/v1/sessions/{id}/artifacts/{artifact} | 按记录读取快照字节，ETag 为带引号的 SHA-256。Web 面板以纯文本预览前 64 KiB 的 md、txt、csv、json、log 文件。 |

上传文件在工作区的独立 mote-upload- 目录下。publish_artifact 是写风险工具，可将工作区内已有普通文件复制成输出快照。所有会话共享工作区，因此只在同一信任域内使用。CLI 的 `mote sessions delete` 会清除数据库内的产物；HTTP DELETE 提供相同的数据库清理。默认保留磁盘文件。显式 purge_files 只处理托管上传，生成目录由部署方管理。快照、日志和 SQLite 均应按敏感数据管理。文件回退仅跟踪内置编辑工具。

### 可选 Office MCP

运行 `python3.13 -m venv /usr/local/mote-office` 与 `/usr/local/mote-office/bin/python -m pip install -r examples/office/requirements.txt`。以下为用户配置片段，请将三个绝对路径替换为实际值。最后一个参数必须与服务工作区相同。只启用审核过的本地进程，MCP 子进程默认只继承基础变量，额外变量写在服务的 env 中。Linux 请将程序和依赖放在沙箱可见的系统目录或工作区内。

```json
{
  "mcp_servers": {
    "office": {
      "enabled": true,
      "command": "/usr/local/mote-office/bin/python",
      "args": ["-I", "/usr/local/mote/examples/office/server.py", "/srv/work"],
      "require_confirmation": true
    }
  }
}
```

在 Web Terminal 上传 UTF-8 CSV，包含 team、amount、status 三列。要求 Agent 对上传路径调用 mcp__office__settlement，再分别对两个返回路径调用 publish_artifact。需要审批的调用会逐次确认。插件把 paid 退款合计到团队净额，排除 pending，拒绝未知状态、超过两位小数的金额以及不安全的团队名。输出为带公式和图表的 XLSX 与含来源路径和摘要的 DOCX。`settlement` 输入 CSV 固定限制为 8 MiB；同一服务还提供 `docx`、`pptx`、`chart` 工具生成通用文档、演示文稿和 PNG 图表，返回工作区相对路径供发布；详见[分析示例](../examples/office/analysis.md)。该样例不解析用户上传的二进制 Office 文件。

## 文件容量与服务探针

配置 files.max_upload_bytes 控制上传、挂载注册和发布，files.max_session_artifacts 控制会话内输入输出总数。0 使用默认值，负值无效，单文件配置最多 1 GiB。/api/v1/doctor 的 file_limits 返回生效值。文件在内存中读取并由存储层保存完整快照；部署方需按并发上传数预留内存与磁盘。编辑、回退和 TUI 导出的上限仍为 8 MiB。

GET /healthz 检查 HTTP 存活。GET /readyz 检查服务未关闭、引擎已初始化、SQLite 可连接、工作区允许创建和删除临时文件，以及每个配置了 required=true 的 MCP 能列出工具。成功返回 200，未就绪返回 503。两个端点免认证且无正文，建议仅对内部探针开放。就绪检查不验证模型凭据或远端推理。原 /health 保留。

## 运行指标与请求关联

设置服务令牌后用 Bearer 访问 GET /metrics。未配置令牌时不注册此路由。每个实例独立统计，进程重启后计数器重新累计。队列深度直接读取当前工作区。

| 指标 | 含义 |
|---|---|
| mote_active_turns | 进入执行阶段的 Web 轮次，含等待审批的轮次 |
| mote_audit_failures_total | 当前运行时审计写入失败累计次数，不包含敏感参数 |
| mote_queue_depth | 等待执行的 followup 数量，不含 steer |
| mote_llm_request_duration_seconds | Web 主轮次每步模型调用耗时，按 provider、model 输出 sum 和 count，含提供商内部重试 |
| mote_llm_tokens_total | 按 provider、model 和 type 汇总模型上报用量，缓存和推理项可能与输入输出重叠 |
| mote_tool_calls_total | 从结束轮次的工具记录按 tool、status 汇总 |

服务在 stderr 写 JSON 轮次日志。通过 X-Request-ID 传入 1 到 128 位字母、数字、下划线、点、冒号或连字符。缺失、非法或命中脱敏规则时重新生成。HTTP 返回同名响应头。排队和执行日志可按 request_id、session_id、turn_id 关联。WS 同一连接复用握手请求 ID。

异步队列、文件与 SSE 用法见 [Python SDK](sdk.md#异步接入)。
