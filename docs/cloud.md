# Mote Cloud 云端 Agent 平台

`platform/cloud` 是基于 Mote 内核构建的网页版云端智能体平台：浏览器里完成**多轮对话 → 上传文件 → 沙箱内分析 → 查看 / 预览 / 下载产物 → 继续追问**，并在个人中心维护 **Skill 技能库** 与 **MCP 服务**。所有应用组件都是无状态的，可部署在**强制多实例、随机路由、无粘性会话**的 Docker 平台之后。

> 本地演示与 E2E 使用内置的确定性 Mock LLM / Mock MCP / Mock COS / Mock 沙箱；生产环境替换为真实 DeepSeek（或 OpenAI 兼容）模型、腾讯 COS、MySQL InnoDB Cluster、Redis Cluster 与真实沙箱服务即可，应用代码不需要改动。

## 快速开始（本地多实例全栈）

前置：Docker（Compose v2）。仓库根目录执行：

```sh
# 1. 构建镜像（React 前端 + Go 控制面 + Mote worker + Mock 服务）
docker build -f deploy/cloud/Dockerfile -t mote-cloud:local .

# 2. 启动全栈：MySQL + 3 主 Redis Cluster + Mock COS + Mock 沙箱 + Mock LLM + Mock MCP + app ×2 + nginx LB
docker compose -f deploy/cloud/docker-compose.yml up -d --wait

# 3. 打开 http://localhost:28080 ，注册任意邮箱（密码 ≥ 8 位）即可使用
```

也可以在仓库根目录一键运行完整验收（会自动构建、检查集群、执行 API/SSE/产物/技能/MCP 流程、重启沙箱验证恢复）：

```sh
./scripts/cloud/e2e.sh
```

本地端口：

| 服务 | 地址 | 说明 |
|---|---|---|
| 统一入口（nginx 随机路由 LB） | `http://localhost:28080` | 前端与 `/api` 都由它转发到 `app` 的两个副本 |
| app 副本 | 内部 `app:8080`，默认 2 副本 | 无状态控制面 + 内嵌前端；`GET /healthz` 返回 `X-Mote-Instance` 便于观察路由 |
| MySQL | `127.0.0.1:13308` | 元数据、会话镜像、用户/技能/MCP 配置（`mote_cloud` 库） |
| Redis Cluster | `127.0.0.1:17011/17012/17013` | 仅 Cluster 模式，3 主节点，应用启动时校验 `cluster_state:ok` |
| Mock COS | `127.0.0.1:19010` | 校验真实 `q-sign-algorithm=sha1` 签名的 COS XML API 子集 |
| Mock 沙箱服务 `sandboxd` | `127.0.0.1:18095` | 启动真实 `mote serve` worker（每会话一个），通过稳定路径 `/workers/<key>` 反向代理 |
| Mock LLM | `127.0.0.1:14020` | 确定性 OpenAI 兼容模型，驱动真实工具调用 |
| Mock MCP | `127.0.0.1:18100` | Streamable HTTP MCP，提供 `get_weather` / `lookup_exchange_rate` |

本地演示体验路径：

1. 注册登录，进入新对话。
2. 上传 CSV（或直接把文件拖进窗口），发送「请分析上传的 CSV 数据，生成报告和图表」。
3. 观察流式输出、工具调用卡片（运行命令 / 发布产物）与产物卡片；点击「预览」查看 Markdown 报告、SVG 图表，或「下载」原文件。
4. 打开「MCP 服务」→「一键填入」本地演示 MCP →「测试连接」；回到对话发送「查询深圳天气」，或在输入框底部「会话配置」中选择本次对话启用的技能与 MCP。
5. 打开「技能库」上传 `SKILL.md` 或包含 `SKILL.md` 的 `.zip` 包；新对话默认启用，也可按会话勾选。

Mock 服务只用于本地演示；生产部署不要暴露 `mock-*` 容器，见[生产部署](#生产部署)。

## 功能清单

| 能力 | 实现 |
|---|---|
| 账号与登录 | 邮箱注册 / 登录、PBKDF2-SHA256 密码哈希、不透明 Bearer Token（MySQL 存哈希）与 HttpOnly Cookie、同源 CSRF 校验 |
| 多轮对话 | 真实 Mote Agent 循环（流式文本、思考过程、工具调用与输出、取消、用量、错误重试）；续聊保留会话历史 |
| 会话隔离 | 每个对话对应独立沙箱 key（`session-<id>`）和独立工作区；会话、文件、技能、MCP 均按 `user_id` 归属校验，跨账号返回 404 |
| 文件上传 | 浏览器 XHR 上传（进度条、拖拽、粘贴文件名保留中文）、服务端校验大小/数量/文件名、对象写入腾讯 COS；发送消息时投递到沙箱工作区并把路径注入提示词 |
| 分析与产物 | Agent 在工作区内执行 Python 等工具；`publish_artifact` 发布的产物在 `done` 前归档到 COS 并入库，支持 Markdown/表格/图片/PDF/代码文本预览与下载 |
| 继续对话 / 恢复 | 消息镜像到 MySQL；worker 重启后自动从持久工作区恢复会话与文件；断线后按游标重放事件 |
| 个人技能库 | 上传 `.md` / `.zip`（校验 `SKILL.md`、frontmatter、路径穿越、zip 炸弹上限）、自动 slug、同名更新版本、启停、查看说明与文件列表、删除；4 个 Mote 内置技能只读展示 |
| 个人 MCP 服务 | 远程 Streamable HTTP MCP 配置（stdio 由 `ALLOW_STDIO_MCP` 开关控制）、Headers / Env 使用 AES-256-GCM 加密保存且不回显、在线握手探测工具列表、启停、删除、按会话勾选 |
| 审批与提问 | `approval_required` / `ask_required` 交互卡片，支持允许/拒绝与结构化问答；刷新后从 worker `/state` 恢复待处理交互 |
| 统一 UI | 单一 React + TypeScript 前端（内嵌进 `app` 二进制）：深林绿侧栏 + 暖纸色内容区、统一设计变量、响应式移动端布局、Toast/Modal/Drawer/预览器 |

## 架构

```mermaid
flowchart LR
    B[浏览器] --> LB[nginx / 平台负载均衡<br/>随机路由 · 无粘性]
    LB --> A1[app 副本 1<br/>UI + API]
    LB --> A2[app 副本 2<br/>UI + API]
    A1 --> DB[(MySQL<br/>元数据 / 会话镜像 / 加密配置)]
    A2 --> DB
    A1 --> R[(Redis Cluster<br/>会话锁 / 路由缓存)]
    A2 --> R
    A1 --> COS[(腾讯 COS<br/>输入文件 / 产物 / 技能包)]
    A2 --> COS
    A1 --> SB[沙箱服务<br/>稳定契约]
    A2 --> SB
    SB --> W1[mote serve · session A<br/>独立工作区/卷]
    SB --> W2[mote serve · session B<br/>独立工作区/卷]
```

| 组件 | 代码 | 职责 |
|---|---|---|
| 控制面 + 静态站点 | `platform/cloud`、`cmd/mote-cloud`、`platform/cloud/web` | 认证、会话/文件/技能/MCP API、SSE 代理、MySQL 存储、Redis Cluster 锁、COS 客户端、内嵌 SPA |
| 本地 Mock 沙箱服务 | `platform/cloud/sandboxd.go`、`cmd/mote-cloud-sandboxd` | 实现 `SandboxService` HTTP 契约：每 key 启动真实 `mote serve` worker，稳定反向代理 `/workers/<key>` |
| Mock COS / LLM / MCP | `cmd/mote-cloud-mock-cos`、`cmd/mote-cloud-mock-llm`、`cmd/mote-cloud-mock-mcp` | 本地演示与 E2E 的可重复外部依赖 |
| Mote 内核 | `cmd/mote`、`internal/...` | 每个沙箱内实际执行对话、工具、技能、MCP、产物发布的 Agent 运行时 |
| 部署 | `deploy/cloud/` | 多阶段 Dockerfile、Compose 全栈、nginx 无状态随机路由配置 |
| 验收 | `scripts/cloud/e2e.sh`、`scripts/cloud/e2e.mjs` | 多实例随机路由 + SSE 断线重连 + 沙箱重启恢复端到端验证 |

### 会话路由保证（随机路由 + 强制多实例）

平台不依赖任何进程内会话状态，也不要求负载均衡开启粘性会话。任意 HTTP / SSE 请求可以落到任意 `app` 副本：

1. **MySQL 是归属与绑定的唯一事实来源。** `sessions` 表保存 `user_id`、`sandbox_id`、`sandbox_url`、`sandbox_token`、`config_hash`、`active_turn_id` 等。每次请求都先按 `session_id + user_id` 从 MySQL 读取会话并校验归属。
2. **会话级互斥使用 Redis Cluster 分布式锁。** 锁键 `mote:cloud:lock:session:{<sid>}` 用 Hash Tag 将同一会话的键固定在同一个 slot；`SET NX PX` 加锁、Lua 比较后释放、后台自动续期。发送消息、修改配置、删除会话、最终同步都在锁内串行化，跨副本并发发送只有一条会被接受。
3. **路由缓存只是定位提示。** `mote:cloud:route:session:{<sid>}` 缓存沙箱地址，减少健康检查；**worker token 永远取自 MySQL**，所以另一个副本重启 worker 换发新 token 后，旧缓存不会导致 401。
4. **沙箱地址对所有副本稳定可达。** 真实沙箱服务与本地 `sandboxd` 都按 key 提供稳定入口（Mock 为 `http://sandboxd:8095/workers/session-<sid>`），worker 进程可以位于任意沙箱节点，由沙箱服务内部路由。
5. **SSE 代理无状态。** 前端提交消息后拿到 `cursor`（提交前 worker 的 `last_seq`），随后带 `Last-Event-ID` 连接 `/api/sessions/{sid}/events`。任何副本都会解析出同一沙箱并代理 worker 的 SSE；断线重连、跨副本重连都由 worker 持久化事件日志按游标重放；游标失效时收到 `resync_required` 并重新拉取会话详情。
6. **后台收尾与恢复不依赖连接所在副本。** `done` 事件转发前，代理副本在会话锁内把 worker 消息镜像到 MySQL、把新产物归档到 COS；提交消息的副本还会启动一个 `watchTurn` 协程，即使浏览器关闭也会在轮次结束后完成同步。若 worker 在两次请求之间死亡，任意副本在锁内调用沙箱 `Ensure`（同 key、同配置哈希即可复用持久工作区重启）并更新 MySQL 绑定后继续服务。
7. **配置变更自动生效。** 发送消息前根据「选中的技能包内容 + MCP 配置 + 模型配置」计算 `config_hash`；与当前不一致时调用沙箱 `Ensure` 携带新配置，沙箱服务在同一工作区上重启 worker，历史消息与文件保留。若 worker 正在生成则返回 409，不会中断进行中的轮次。

### 数据与外部依赖

**MySQL（仅 MySQL，无 SQLite 回退）**

- `platform/cloud/store.go` 启动时用 `SELECT GET_LOCK('mote_cloud_schema_migration')` 串行迁移，多副本同时启动安全。
- 表：`users`、`auth_tokens`、`sessions`、`messages`（worker 规范消息的镜像）、`files`（输入 / 产物）、`skills`、`mcp_servers`、`schema_migrations`。全部 InnoDB / utf8mb4，无外键，显式主键与唯一键；会话删除在事务内清理 `messages`/`files`/`sessions`。
- 生产建议使用 MySQL InnoDB Cluster 单主写入口。

**Redis（仅 Cluster 模式）**

- `NewRedisCluster` 只构造 `redis.ClusterClient`，启动时校验 `CLUSTER INFO` 的 `cluster_state:ok` 且 `cluster_known_nodes >= 3`；单机 Redis 会连接失败，不存在降级路径。
- 键：会话锁 `mote:cloud:lock:session:{<sid>}`、路由缓存 `mote:cloud:route:session:{<sid>}`；所有脚本只操作单 key，无跨 slot 事务。

**腾讯 COS（原生 XML API）**

- `platform/cloud/cos.go` 实现 `PUT / GET / DELETE` 对象与 `q-sign-algorithm=sha1` 签名（`Authorization: q-sign-algorithm=sha1&q-ak=...&q-key-time=...&q-header-list=host&q-url-param-list=&q-signature=...`），支持临时密钥 `COS_SESSION_TOKEN`（`x-cos-security-token`）。
- 对象键：`users/<uid>/sessions/<sid>/files/<fileID>`、`users/<uid>/skills/<skillID>.zip`。上传 / 产物归档 / 下载 / 技能包读取都由后端流式访问 COS；浏览器不接触 COS 密钥。
- 本地 `mote-cloud-mock-cos` 用相同算法独立验签，确保签名、路径编码与请求头在本地被真实校验。

**沙箱服务契约**

`SandboxService` 是平台与执行层之间唯一接口；本地 Mock 与真实沙箱网关共用同一 REST 契约：

```http
POST /v1/sandboxes/ensure
Authorization: Bearer <SANDBOX_TOKEN>
Content-Type: application/json

{
  "key": "session-<sessionId>",
  "config_hash": "<sha256>",
  "config": { "...": "Mote config.json（含 profiles、mcp_servers、files 等）" },
  "skills": [{"slug": "weekly-report", "files": {"SKILL.md": "<base64>", "scripts/a.py": "<base64>"}}],
  "env": {"MOTE_CLOUD_LLM_KEY": "<LLM API key>"},
  "max_upload_bytes": 52428800
}
```

响应 `{"id": "...", "base_url": "http://<stable-endpoint>/...", "token": "<worker bearer token>", "restarted": true}`。语义要求：

- **幂等**：同 key 且同 `config_hash` 的存活 worker 直接复用；`config_hash` 变化时保留工作区目录并重启 worker；worker 死亡时从同一持久工作区重建并返回新 token。
- **稳定可达**：`base_url` 必须能被所有 `app` 副本访问，且必须支持 `GET /readyz` 以及代理 `base_url + /api/v1/...` 与 `base_url + /readyz`。本地 `sandboxd` 将 `/workers/<key>/...` 反向代理到本机 `127.0.0.1:<随机端口>` 的 `mote serve`。
- **隔离**：每个 key 独立工作区 / 卷、CPU/内存/PID 限制与网络出口策略由真实沙箱平台负责；平台下发给 worker 的配置关闭 Mote 插件、禁用浏览器工具，MCP 仅使用个人配置。
- `DELETE /v1/sandboxes/{key}` 停止 worker 并清理工作区。

真实沙箱适配方式：实现上述两个 HTTP 端点，或在 `platform/cloud/sandbox.go` 的 `SandboxService` 接口写一个适配器，注入 `NewServer`。`Ensure` 请求中的 `config` 直接写入 worker 的 `MOTE_CONFIG_DIR/config.json`，`skills` 写入 `MOTE_CONFIG_DIR/skills/<slug>/...`，`env` 作为额外进程环境变量；随后启动：

```sh
mote serve --host 127.0.0.1 --port 0 --print-ready --no-web --files \
  --token "$WORKER_TOKEN" --workspace "$WORK/work" --max-upload-bytes 52428800
```

### 文件、产物与同步

- 上传：`POST /api/sessions/{sid}/files?name=...`（原始字节）→ 临时文件校验 → COS `PUT` → `files` 表记录 `uploaded`。发送消息时按 `file_ids` 把尚未投递的文件流式上传到 worker `/uploads`，记录 `worker_artifact_id` 与工作区路径，并在用户消息末尾附加附件路径说明块（前端渲染时隐藏）。
- 产物：worker `publish_artifact` 发布输出后，平台在 `done` 前调用 worker `/artifacts` 与 `/artifacts/{id}`，将输出复制到 COS，`files` 记录 `kind=output, status=ready`；重复归档由唯一键 `(session_id, worker_artifact_id)` 去重。
- 预览 / 下载：`GET /api/sessions/{sid}/files/{fid}/content?inline=1|preview=1` 与 `/download`。文本预览最多 512 KiB 并返回 `X-Preview-Truncated`；`inline` 仅允许图片、SVG、PDF，其余强制附件，所有内容带 `X-Content-Type-Options: nosniff` 与 `Content-Security-Policy: sandbox`，Markdown 预览不渲染原始 HTML。
- 数量与大小：`MAX_UPLOAD_BYTES`（默认 50 MiB）与 `MAX_SESSION_ARTIFACTS`（默认 64）同时约束上传与归档。

### 技能与 MCP

- 技能解析（`platform/cloud/skills.go`）：`.md` 直接作为 `SKILL.md`；`.zip` 需在根目录或单一顶层目录包含 `SKILL.md`，剥离前缀后存储为确定性 zip 放入 COS。拒绝路径穿越、符号链接、重复路径、非 UTF-8 `SKILL.md`、解压超过 16 MiB 或超过 200 个文件。slug 取 frontmatter `name`，为空时取文件名；中文名称无法生成 slug 时回退 `skill-<随机>`。同名 slug 再次上传会替换内容并递增版本号。
- MCP 解析（`platform/cloud/mcp.go`）：当前部署默认支持远程 Streamable HTTP；stdio 仅在 `ALLOW_STDIO_MCP=true` 时开放并在沙箱内启动。Headers / Env 使用 `MOTE_CLOUD_SECRET_KEY` 派生的 AES-256-GCM 密钥加密；列表接口只返回键名，编辑时留空表示保留原值。`POST /api/mcp/{id}/test` 使用与 Mote 相同的 MCP Go SDK 完成握手并列出工具，结果记录在卡片上。
- 生效方式：新对话默认选中当前启用的个人技能与 MCP；可在「会话配置」中按对话调整。删除或停用技能 / MCP 后，相关会话在下一条消息发送前自动以新配置重启 worker。

## HTTP API 摘要

除 `/healthz`、`/readyz`、`/api/capabilities`、`/api/auth/register|login` 外均需 `Authorization: Bearer <token>` 或登录 Cookie。错误格式统一为 `{"code": "...", "error": "..."}`。

| 方法与路径 | 说明 |
|---|---|
| `POST /api/auth/register` `POST /api/auth/login` `POST /api/auth/logout` `GET /api/auth/me` | 账号、会话令牌与用量 |
| `GET /api/capabilities` | 模型名、功能开关、限制、`demo_mcp_url` |
| `GET/POST /api/sessions`、`GET/PATCH/DELETE /api/sessions/{sid}` | 对话列表（`?q=` 搜索）、创建、详情（含镜像消息、文件、实时状态、运行时摘要）、重命名 / 更新选中技能与 MCP、删除 |
| `POST /api/sessions/{sid}/prompt` | 提交一轮 `{content, file_ids}`（`Idempotency-Key` 可选），返回 `turn_id` 与 SSE 起始 `cursor` |
| `GET /api/sessions/{sid}/events` | SSE 事件流；`Last-Event-ID` 或 `?last_seq=` 指定游标 |
| `POST /api/sessions/{sid}/cancel` | 取消当前轮次 |
| `POST /api/sessions/{sid}/approvals/{id}`、`/asks/{id}` | 提交审批 `{approved, always_allow}` 或回答 `{answer}` / `{answers}` / `{cancelled}` |
| `POST/GET /api/sessions/{sid}/files`、`DELETE .../files/{fid}` | 上传、列出、删除输入文件 |
| `GET .../files/{fid}/content?inline=1&preview=1`、`.../download` | 预览与下载 |
| `GET/POST /api/skills`、`GET/PATCH/DELETE /api/skills/{id}` | 技能库列表（含内置技能）、上传（multipart `file`）、详情、启停、删除 |
| `GET/POST /api/mcp`、`PUT/DELETE /api/mcp/{id}`、`POST /api/mcp/{id}/test` | MCP 服务列表、创建、更新、删除、在线测试 |

## 生产部署

### 拓扑要求

- **app**：同一镜像至少 2 副本，放在随机路由 / 轮询的负载均衡后；不需要粘性会话。`GET /readyz` 已检查 MySQL 与 Redis Cluster；`/healthz` 仅进程存活。SSE 需要 LB 关闭响应缓冲（参考 `deploy/cloud/nginx/nginx.conf` 的 `proxy_buffering off` 与长 `proxy_read_timeout`）。
- **MySQL**：InnoDB Cluster 单主写入口；`MYSQL_DSN` 形如 `user:pass@tcp(host:3306)/mote_cloud?parseTime=true&loc=UTC&charset=utf8mb4`。数据库需预先存在；启动时自动迁移。
- **Redis Cluster**：至少 3 个主节点（生产建议 3 主 3 从），`REDIS_ADDRS=host1:6379,host2:6379,host3:6379`，按需设置 `REDIS_PASSWORD` / `REDIS_USERNAME`。不提供单机模式。
- **腾讯 COS**：清空 `COS_ENDPOINT`、设置 `COS_USE_SSL=true`、`COS_SECRET_ID`、`COS_SECRET_KEY`、`COS_REGION`、`COS_BUCKET`（`<bucket>-<appid>`）。建议使用子账号最小权限（仅该 bucket 的对象读写删）与临时密钥 `COS_SESSION_TOKEN`。
- **沙箱服务**：部署实现上述 `/v1/sandboxes/ensure` 与 `DELETE /v1/sandboxes/{key}` 契约的服务（或自行适配 `SandboxService`）。每个会话一个隔离工作区；同一 key 必须可跨副本稳定寻址；worker 镜像内需有 `mote`、Python 3 及所需工具。`SANDBOX_URL` 指向该服务，`SANDBOX_TOKEN` 为内部鉴权令牌。
- **模型**：设置 `LLM_PROVIDER`（`deepseek` / `openai` / `anthropic` 或任意 OpenAI 兼容名称）、`LLM_BASE_URL`、`LLM_MODEL`、`LLM_API_KEY`、`LLM_REQUIRES_API_KEY=true`。LLM Key 仅通过沙箱 `Ensure` 的 `env` 注入 worker，不写入 MySQL / COS / 浏览器；worker 配置使用 `api_key_env: MOTE_CLOUD_LLM_KEY`。

### 关键环境变量

| 变量 | 必填 | 说明 |
|---|---|---|
| `MYSQL_DSN` | 是 | MySQL 连接串 |
| `REDIS_ADDRS` | 是 | Redis Cluster 节点列表（逗号分隔） |
| `REDIS_PASSWORD` / `REDIS_USERNAME` | 否 | Redis ACL |
| `COS_SECRET_ID` / `COS_SECRET_KEY` / `COS_BUCKET` | 是 | COS 凭据与 bucket；`COS_REGION` 默认 `ap-guangzhou` |
| `COS_ENDPOINT` / `COS_USE_SSL` | 否 | 仅本地 Mock COS 覆盖；真实 COS 留空并保持 SSL |
| `COS_SESSION_TOKEN` | 否 | 临时密钥 token |
| `SANDBOX_URL` / `SANDBOX_TOKEN` | 是 / 否 | 沙箱服务地址与内部鉴权 |
| `MOTE_CLOUD_SECRET_KEY` | 是 | 所有副本一致的共享密钥，用于加密 MCP 凭据（至少 32 字节随机值） |
| `LLM_PROVIDER` / `LLM_BASE_URL` / `LLM_MODEL` / `LLM_API_KEY` / `LLM_REQUIRES_API_KEY` | 是 | 模型配置 |
| `COOKIE_SECURE` | 否 | 生产应为 `true`（HTTPS） |
| `SESSION_TTL` | 否 | 登录令牌有效期，默认 `168h` |
| `MAX_UPLOAD_BYTES` / `MAX_SESSION_ARTIFACTS` | 否 | 默认 `52428800` / `64` |
| `ALLOW_STDIO_MCP` | 否 | 默认 `false`；开启后允许用户配置在沙箱内运行的 stdio MCP |
| `DISABLE_SIGNUP` | 否 | 关闭自助注册 |
| `DEMO_MCP_URL` | 否 | 仅本地演示提示，生产请留空 |
| `MOTE_CLOUD_LISTEN` | 否 | 默认 `:8080` |

Docker 镜像支持以不同命令复用同一运行时镜像（`mote-cloud` 默认、`mote-cloud-sandboxd`、`mote` 等）；生产应只发布 `mote-cloud`，Mock 二进制仅用于本地演示。若使用容器编排平台，请为 `app` 配置 ≥2 副本、`/healthz` 与 `/readyz` 探针、优雅关闭（应用处理 SIGTERM，SSE / 轮次提交会在锁内安全收尾），并把 TLS 终止放在入口代理。

### 已知边界

- 本地 `sandboxd` 是**外部沙箱服务的 Mock**：单实例、以本机子进程运行 worker，不具备真实资源隔离；生产必须替换为真实沙箱服务，不能把 `sandboxd` 当作多租户隔离边界。
- Mock LLM 只用于演示与回归（确定性脚本：分析 CSV、加载技能、调用 MCP），不代表真实模型能力；接入真实模型后产物质量由模型与 Mote 工具策略决定。
- 尚未实现：租户 / 团队与 RBAC、计费与配额中心、管理员后台、图片消息输入、WebSocket 双向代理（客户端统一使用 HTTP + SSE）、对象生命周期自动清理与病毒扫描。
- 平台没有内置模型推理网关：`LLM_API_KEY` 会进入沙箱进程环境变量；对多租户强隔离场景，请让沙箱只访问内部 LLM 代理，由代理注入真实上游密钥。
- 跨副本同步依赖 MySQL 镜像 + COS；`messages` 镜像在 `done` 或空闲读取时更新，进行中的轮次实时内容由 SSE 与 worker `/state` 草稿提供。

## 验证与测试

```sh
# 后端单元测试（技能/zip 校验、MCP 校验、加解密、COS 客户端、标题与附件、配置 JSON）
go test ./platform/cloud

# 双副本集成测试（真实 MySQL + Redis Cluster + 伪 worker）：跨副本上传/提示/SSE/归档、
# 并发互斥、配置变更重启、跨账号隔离、MCP 密钥保留
docker exec mote-cloud-mysql-1 mysql -uroot -proot -e \
  "CREATE DATABASE IF NOT EXISTS mote_cloud_test; GRANT ALL ON mote_cloud_test.* TO 'motecloud'@'%'; FLUSH PRIVILEGES;"
docker run --rm --network mote-cloud_cloudnet -v "$PWD":/src -v "$(go env GOMODCACHE)":/go/pkg/mod:ro -w /src \
  -e GOMODCACHE=/go/pkg/mod -e GOCACHE=/tmp/gocache \
  -e MOTE_CLOUD_TEST_MYSQL_DSN='motecloud:motecloud@tcp(172.31.0.21:3306)/mote_cloud_test?parseTime=true&loc=UTC&charset=utf8mb4' \
  -e MOTE_CLOUD_TEST_REDIS_ADDRS='172.31.0.11:6379,172.31.0.12:6379,172.31.0.13:6379' \
  golang:1.27-bookworm go test ./platform/cloud -run TestCloudIntegrationTwoReplicas -v -count=1

# 全栈端到端（真实 Mote worker + 真实 MySQL/Redis Cluster + 签名校验的 Mock COS + 随机路由 LB）
./scripts/cloud/e2e.sh
```

`e2e.sh` 已验证：两个 `app` 副本被 LB 实际随机命中；同一会话的上传 / 提示 / SSE 连接分散在不同副本；SSE 中途断开后带 `Last-Event-ID` 重连到另一个副本仍完整收到 `done`；技能加载、三个产物发布、MCP 调用、Markdown/SVG 预览与下载、续聊全部成功；重启 `sandboxd` 终止全部 worker 后，会话在新 worker 上恢复（含新 token 与 MCP 重连）并成功完成下一轮。

前端本地开发：

```sh
cd platform/cloud/web
npm install
npm run dev            # http://127.0.0.1:5173，代理 /api 到 MOTE_API_TARGET（默认 127.0.0.1:8080）
npm run build          # 输出 dist/，随后在仓库根目录 go build 会把 dist 内嵌进二进制
```
