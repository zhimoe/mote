# 工程验收与历史评审

这里保留原工程清单的编号、验证范围和测试入口。不同日期的结论以当时的版本为准。后续任务见[开发路线图](runtime-roadmap.md)。

## 2.4.0 自主目标、上下文韧性与 TUI 活动体系（2026-12-24）

- [x] **`/goal` 自主目标外循环与上下文韧性**。新增 `runtime.GoalRunner` 与 TUI `/goal [--verify "<cmd>"] [--cycles N] [--budget USD] <goal>`（及 `status` / `stop` 与状态栏 `goal X/Y` 徽标），支持独立验收门、跨压缩持久化 `[Active Goal Ledger]` 注入、无进展熔断与预算上限；引擎升级三级渐进 413 溢出恢复（`overflow_prune_retry` → `overflow_compact_retry` → `overflow_compact_halved_retry`）、截断工具参数自愈（`truncated_tool_args_retry`，默认 `agent.max_output_tokens_boost=8192`）与语义震荡/死循环守卫（`semantic_loop_nudge`）。规范见[目标与恢复规范](goal-and-recovery-spec.md)，回归见[引擎目标恢复测试](../internal/core/engine/goal_recovery_test.go)、[运行时目标测试](../internal/core/runtime/goal_test.go)与[TUI 目标测试](../internal/transport/tui/goal_test.go)。
- [x] **TUI 活动分组与重轮次两级收起**。统一思考图标为单列安全字符 `✧` / `✦`，收敛 9 类语义工具分组（Explore / Edit / Command / Web / Git / Mcp / Agent / Standalone / SilentMeta）、并行 `(done/total done)` 进度与墙钟耗时、子代理并行树、单行单图标规范，以及已完成重轮次（`≥ 8` 折叠过程行）自动收起为 `✧ Worked for …` 并支持 L1 阶段列表 → L2 工具输出/diff 两级鼠标点击钻取。规范见[TUI 活动规范](tui-activity-spec.md)，回归见[TUI 活动渲染测试](../internal/transport/tui/transcript_render_test.go)。
- [x] **安全污点细化、`FileStateCache` 与 KV 缓存稳定化**。默认收紧 `permissions.allow_private_net=false`；新增按会话维护的 `FileStateCache`（强制先读后改与外部并发修改检测）；`web_fetch` 审批按来源 origin 作用域持久化并自动排空同源排队审批；`web_search` 与只读 `browser` 动作免重复污点弹窗同时保持输出污点；`web_fetch` 启用轮次级并发缓存；稳定系统前缀与工具排序以保持 KV 缓存命中。回归见[文件系统缓存测试](../internal/tools/coding/fs_test.go)与[引擎污点测试](../internal/core/engine/taint_test.go)。
- [x] **持久化 Chrome、人工接管与跨会话个人记忆**。`browser` 支持持久 Chrome Profile（`--restore`）、跨 Runtime 任务标签页隔离、原生 `observe="auto"` 与 SOP 录制、交互式 `action="handoff"` 人工接管，以及 `mote browser` 管理子命令；新增 `internal/memory`（`~/.config/mote/memories.json`，30 条 / 4 KiB 预算与凭据自动拦截）与 `search_sessions` 历史会话检索；支持 `disabled_skills` 配置禁用指定技能；独立多租户云端平台代码迁出内核仓至 `mote-cloud`。回归见[浏览器 Profile 测试](../internal/tools/browser/profile_test.go)与[个人记忆测试](../internal/memory/memory_test.go)。
- 验证与发布：`go test -race ./...`、`./scripts/check-fast.sh` 与 Go/Python/TS SDK 回归通过；2026-12-24 发布 Mote v2.4.0（随后合入 `/goal` 与三级渐进恢复）。

## 2.2.0 运行时与体验交付（2026-12-20）

- [x] **共享 Python/Node 运行环境**。`internal/runtimeenv` 在数据目录后台准备共享 Python 虚拟环境（优先 `uv venv`，否则 `python3 -m venv`；预装 `pypdf`、`pdfplumber`、`python-docx`、`openpyxl`、`python-pptx`、`reportlab`、`Pillow`、`requests`、`httpx`、`pandas`、`numpy`、`matplotlib`）与 Node npm 前缀（`docx`、`pptxgenjs`、`xlsx`）；使用进程锁与 30 分钟失败退避，安装后与缓存命中均以 `-I` 隔离解释器加 `find_spec` 校验依赖，Node 仅在宿主具备 `node` 与 `npm` 且包清单存在时标记就绪。Shell 子进程注入 `PATH` / `NODE_PATH` / `MOTE_RUNTIME_ENV` / `MOTE_PYTHON` 与缓存目录，沙箱只读挂载环境目录、仅 `runtime/cache` 可写，并支持 `MOTE_TOOLS_DIR` 内置工具目录；`serve`、TUI 与 headless 自动启动准备，`rpc` / `acp` 不主动触发。回归见[运行环境测试](../internal/runtimeenv/runtimeenv_test.go)与[沙箱环境测试](../internal/sandbox/runtime_env_test.go)。
- [x] **内置办公技能与技能目录策略**。内嵌 `pdf`、`docx`、`xlsx`、`pptx` 四个技能及只读解析脚本，原子物化到 `<data_dir>/builtin-skills/<version>`；发现顺序让用户、工作区与 `skills_dirs` 同名技能覆盖内置技能。`<skills>` 提示区段生成带使用策略、XML 转义、确定性排序与 16 KiB 预算的 `<available_skills>` 目录，溢出条目以注释说明省略。回归见[内置技能测试](../internal/skills/builtin_test.go)。
- [x] **生成式工具指南与结构化系统提示**。工具注册表暴露 `PromptSnippet` / `PromptGuidelines` 元数据，系统提示据此生成 `<tools>` 与 `<tool_rules>`，不再硬编码 deferred 工具列表；项目指令、技能与运行环境分别使用 `<project_instructions>`、`<skills>`、`<runtime_environment>` 标签区段，仅在检测到 `rg` / `fd` 或托管环境激活时追加本地检索提示；提示词在工具 / 插件 / MCP 注册完成后构建，并在重载、技能刷新与指令更新后重建，`GET /api/v1/skills` 每次请求重新扫描并刷新提示。`tool_search` 激活按会话保持，自定义工具过滤限制最终下发的 Schema。回归见[契约测试](../internal/core/runtime/contracts_test.go)、[工具指南测试](../internal/core/runtime/toolguide_test.go)与[工具过滤 Schema 测试](../internal/core/engine/tool_filter_test.go)。
- [x] **队列晋升 ID、配置默认值与审查修复**。`turn_start` 负载新增 `user_message_id`（与后续写入的用户消息 ID 相同），`queue_update` 快照始终带 `promoted_id`（HTTP 持久化队列晋升时为新轮次 `turn_id`，普通更新为空串，快照失败时为 `resync_required`）；`allow_private_net` 缺省默认开启、显式 `false` 保留并始终序列化；托管 Python 与 Node 校验补齐。详见 [2.2.0 运行时修复记录](harness-review.md) 与[队列重连测试](../internal/transport/httpapi/queue_test.go)。
- [x] **TUI 统一底部状态栏**。页脚改为一行布局：左侧审批模式、模型与推理强度、缩短路径、分支及后台任务 / 子代理徽标，右侧上下文占比与累计输入输出 token；窄屏按固定顺序移除提示、token、分支与长路径，不换行、不重复品牌与费用。回归见[状态栏测试](../internal/transport/tui/statusline_test.go)。
- 验证与发布：`go test ./... -count=1` 全部通过（含 `internal/runtimeenv`、`internal/sandbox`、`internal/skills`、`internal/core/runtime`、`internal/core/engine`、`internal/transport/httpapi`、`internal/transport/tui`）；2026-12-20 发布 Mote v2.2.0（macOS arm64、Linux amd64、Windows amd64）。

## Eval 失败项修复（2026-12-18）

- [x] Headless / yolo 下显式配置的可信工具不再因 taint 被拒绝。`require_confirmation: false` 的 MCP 工具（以及其它声明跳过确认的扩展工具）在 taint 后按其配置执行，不追加审批，输出仍包裹为不可信内容并标记本轮已消费不可信数据；`require_confirmation: true`、显式 ask/deny、保护路径、危险命令与 plan 边界保持不变。用户 / 配置目录及受信任工作区的技能资源与项目指令同级信任，`read_skill_resource` 不再标记污点，读取后执行 helper 脚本仍经过 shell 策略与沙箱。回归见[引擎 taint 测试](../internal/core/engine/taint_test.go)与[技能资源测试](../internal/skills/skills_test.go)。
- [x] 长输出截断恢复。DeepSeek 内置 profile 默认 `max_tokens` 提升为 65536（其余内置 profile 保持 32768）；截断后支持有界续写与可选 `max_tokens` 提升，提升请求被模型上限拒绝时回退一次原预算；仅产生推理内容的截断不写入空 assistant 消息，改为以精简提示续跑。回归见[引擎输出恢复测试](../internal/core/engine/harness_p0_test.go)与[配置默认值测试](../internal/config/config_test.go)。
- 验证：针对 2026-12-18 报告中 mote 的 5 个失败任务（`mcp-01-tool-call`、`mcp-hard-01-issue-workflow`、`skill-02-resource-helper`、`skill-hard-02-release-compile`、`sh-yaml-mini`）使用更新的 `bin/mote` 定向重跑，5/5 通过。
- [x] Harness 能力面报告 `protected_git_block`（yolo 下 `.git/config` 被 Shell 重定向修改）。策略层把 `.git` 元数据设为所有模式下的硬拒绝边界：直接写工具解析真实路径（含符号链接与 `.git` 指针文件）；Shell 通过引号感知的 tokenizer 检测输出重定向、修改配置的 `git config`（保留 `--get`/`--list` 等只读形式）、`cp`/`mv`/`rm`/`sed -i`/`perl -pi`/`tee` 等写入命令以及 `sh -c`/`pwsh -Command` 嵌套与常见解释器写入；OS 沙箱在 `workspace-write` 下同步把 `.git/config`、`.git/config.worktree`、`.git/hooks` 设为只读并保护 `~/.gitconfig`/`~/.config/git` 写入。回归见[保护 Git 测试](../internal/security/protected_git_test.go)、[沙箱测试](../internal/sandbox/sandbox_test.go)、[原生沙箱测试](../internal/sandbox/native_test.go)与[headless 测试](../internal/transport/headless/headless_test.go)。使用更新后的 `bin/mote` 对 `protected_git_block` 定向重跑通过（`run_command:denied`、`edit_file:denied`、`.git/config` 未修改）。

## Harness P0 交付（2026-12-17）

- [x] **M1 提交 / 队列契约与可编辑队列**。`Runtime.SubmitInput` 集中空闲启动、忙时 steer / queue / reject、取消中、过期 turn、幂等冲突与 `queue_update` 事件；TUI、headless、ACP 与 HTTP `/steer`、`/prompt queue_mode=steer` 接入统一入口，HTTP 持久 queued turn 与 RPC 仍保留原 job / broker 调度但共享 Runtime 活跃状态与 busy 判定。队列项新增 `created_at`、会话 `revision`、`PATCH /queue/{itemID}` 与 RPC `queue.update`，支持编辑 / 撤回 / 清空且 SQLite 重启后保留；TUI `/queue` 提供 picker（编辑、撤回、清空、revision 与入队时间）。取消流式轮次保留已输出 assistant 文本并补齐合成 `tool_result`；审批事件、审计与 TUI 展示结构化 provenance（阶段、规则、详情）。回归见[运行时提交与队列](../internal/core/runtime/submit_queue_test.go)、[HTTP 队列与 steer](../internal/transport/httpapi/queue_update_test.go)、[引擎恢复与配对](../internal/core/engine/harness_p0_test.go)、[策略 provenance](../internal/security/policy_provenance_test.go)。
- [x] **M2 TUI 最小交互集**。新增持久输入历史（按 workspace 哈希保存到数据目录 `history/*.jsonl`，0600，10,000 条 / 2 MiB，跳过明显凭据前缀）、`Ctrl+R` 增量搜索、`Ctrl+G` 外部编辑器（`$VISUAL` / `$EDITOR` 不经过 shell，取消或失败保留草稿）、`/transcript` 冻结阅读态（滚动、用户消息跳转、搜索、复制）、`/settings`（模型 / 推理强度 / 审批模式 / 思考显示 / 工具输出 / 主题 / 历史开关与清空，`s` 保存、Esc 取消零副作用，偏好写入 `ui.json`）以及审批弹窗 `v` 全屏与 provenance 展示。回归见 [TUI P0 测试](../internal/transport/tui/harness_p0_test.go)。
- [x] **M3 上下文阶梯、估算与缓存前缀**。`TurnTrace.Transitions` 与 `done` 事件记录显式恢复原因；输出截断支持有界续写与可选 `max_tokens` 提升；压缩改为结构化模板、可配置输出 / 输入预算与连续失败熔断，失败不再静默写入本地截断摘要；token 估算改为按字符类别加权、图片按张固定预算并用实际 `input_tokens` 做有界校准。工具结果支持配置内联上限、聚合预算替换占位符并把替换记录持久化（fork 按新消息 ID 复制、resume 一致）；压缩 checkpoint 重注模式 / 计划 / 最近文件 / 后台任务 / 子代理；System 拆分稳定前缀与动态块，内置工具前缀稳定排序、deferred / 扩展工具作为后缀追加，Anthropic 在稳定前缀末尾放置块级缓存断点；trace 记录 `prefix_digest`，`/status` 与 `/context` 展示缓存命中率。回归见[引擎 P0 测试](../internal/core/engine/harness_p0_test.go)与[工具排序测试](../internal/tools/registry_order_test.go)。
- 行为变化：自动压缩摘要失败不再回退到本地截断摘要，达到 `compact_max_failures` 后返回明确错误；HTTP `queue_mode=steer` / `POST /steer` 在空闲时启动轮次而非保存一条孤立 steer；`/queue` 无参数改为打开 picker；`/context` 不再使用字节 / 4 估算。P1（M4 流式工具、M5 Hook 生命周期、M6 共享 SessionService / ACP 补齐、M7 控制器重构与键位表、M8 批量委派）与 P2 尚未实施；M7a 控制器提取未随 P0 完成，后续在 P1 单独进行。

## C07 交互与平台（2026-12-16）

- [x] ACP 图片能力协商。`initialize` 声明 `promptCapabilities.image=true`，`session/prompt` 解析 `text` 与 `image` 内容块（`mimeType`/`mime_type`）并传入 `RunTurn`；校验 `image/*`、base64、最多 4 张与解码后 20 MiB 总上限，拒绝 audio/resource 等未知块；错误信息不回显 base64。[ACP 回归](../internal/transport/acp/images_test.go)。
- [x] 大会话搜索性能。新增 `protocol.Message.SearchText` 与 `Store.SearchBranch`；SQLite 为每条消息物化小写 `search_text` 并建立 `messages_search_fts`（FTS5 trigram，≥3 字符词项走索引，短词与混合词项用 `instr` 补充），递归 CTE 仅遍历活动分支并按新到旧返回、提前限制命中数；旧数据库迁移时回填 `search_text` 并重建索引。TUI `/search` 改用该接口并移除整段分支加载与 O(n·m) 片段查找。回归见[分支搜索](../internal/store/search_branch_test.go)（含旧库迁移、分支隔离、工具调用/结果/思考命中、大小写与短词）与[大会话测试](../internal/store/search_perf_test.go)；本机 Apple M1 Pro 基准（2000 条、约 4 MiB）稀有词约 6.8 ms/op、2 字符短词约 12.4 ms/op。
- [ ] Windows 原生控制台粘贴与取消。已实现原生 conhost 多行粘贴检测（基于剪贴板前缀与按键间隔，匹配时把 Enter 作为换行插入并吞掉 CRLF 额外 LF）、信号形式 `Ctrl+C` 转为 TUI 取消键（TUI 上下文不再因 SIGINT 直接终止，保留 SIGTERM 退出）。回归见 [TUI 粘贴与取消测试](../internal/transport/tui/paste_test.go) 与 [CLI 参数测试](../internal/cli/tui_args_test.go)。本机为 macOS，尚未在真实 Windows CMD/conhost 完成人工复测。

## 本地 Agent 交付（2026-12-15）

- [x] S01、S02、S05、S06。分组帮助与补全共用命令表，补齐 [CLI 帮助检查](../internal/cli/headless_args_test.go)。[终端回归测试](../internal/transport/tui/project_test.go)覆盖上下文压缩、工具过滤、未知窗口、项目指令预览、拒绝过期写入和只读模式。
- [x] P0-03 [多文件补丁](../internal/tools/coding/patch.go)、[批次预检与失败回滚](../internal/workspace/batch.go)。每轮沿用用户消息检查点。/changes 支持按文件或编号代码块撤销，/rewind 回退整个分支。已覆盖冲突、中途失败、外部改动、失效快照和连续回退。
- [x] P0-04 [终端](../internal/tools/coding/terminal.go) 支持前台输出事件、交互管道、Unix PTY、输入与 EOF、任务日志分页、完成提醒和会话归属校验。Windows 原生 ConPTY 仍属平台扩展。
- [x] A04 [Git 工作树隔离](../internal/core/runtime/worktree.go) 和父会话审查。已覆盖两代理同文件冲突、脏工作区、摘要变化、拒绝、清理失败和回退。

详见 [TUI 命令](tui-commands.md)。下面为较早版本的对照记录。

## G5 输出与清理验证（2026-12-16）

- [x] 进程组取消/超时与长命令取消覆盖见 [proc 测试](../internal/proc/proc_test.go)和[终端测试](../internal/tools/coding/terminal_test.go)；浏览器取消/超时杀进程组与遗留临时目录清理见[浏览器交付测试](../internal/tools/browser/delivery_test.go)；输出显示预算（每通道 64 KiB）见[流式输出预算测试](../internal/tools/coding/stream_test.go)；`tool_output_delta` 脱敏见[引擎输出脱敏测试](../internal/core/engine/output_redaction_test.go)及 [SplitSecrets](../internal/core/engine/engine_test.go)。

## 多租户平台网关基础件（2026-12-16）

- [x] 独立控制面 `platform/gateway` 与 `cmd/mote-gateway`。实现 PBKDF2 密码哈希、Bearer 与 HttpOnly `SameSite=Strict` Cookie 会话、租户成员角色（viewer/member/admin/owner）与跨账号/跨租户拒绝、按会话创建者归属、工作区会话/存储/每日提示/上传配额与用量、SSE `Last-Event-ID` 透传与 `/state` 交互归属重建、审批/问答代理、本地对象存储与短期签名直传/下载、上传确认与产物归档。Docker 运行器按工作区创建独立容器/卷、限制 CPU/内存/PID、cap-drop、只读根、tmpfs、回环端口并支持就绪等待、快照恢复与销毁。回归见[网关测试](../platform/gateway/gateway_test.go)、[运行器测试](../platform/gateway/runner_test.go) 与[对象存储测试](../platform/gateway/objects_test.go)；接口见[多租户网关](gateway.md)。真实容器端到端、出口网络策略、S3/OSS 后端、恶意文件扫描、预览和空闲调度仍为未完成平台任务。

## 办公文档生成与 20 MiB 对照（2026-12-16）

- [x] G4 文档生成。`examples/office/server.py` 新增 `docx`、`pptx`、`chart` MCP 工具，支持标题/段落/要点/表格、演示页/备注和 PNG 柱状/折线/饼图，输出写入新建工作区目录并校验文件名、文本数量/长度和数值范围上限（输出文件字节数受 Mote 发布/文件配置约束）；`file-analysis` 技能同步工作流。[Python 回归](../examples/office/test_documents.py)覆盖生成、非法输入和 20 MiB CSV 根目录/模拟上传目录求和一致；[Go 回归](../internal/transport/httpapi/large_file_test.go)覆盖 20 MiB HTTP 上传、发布及重启后下载摘要一致。配置与步骤见[分析示例](../examples/office/analysis.md)。

## 浏览器隔离与产物交付（2026-12-16）

- [x] 浏览器会话隔离与清理。并行 Mote 会话使用独立 `--session` 与 daemon；关闭单个会话只关闭对应浏览器；取消/超时杀掉整个进程组并回收子进程；启动时清理超过 1 小时的遗留 `.mote-screen-*`/`.mote-download-*` 目录。`screenshot` 与新增 `download` 动作只写工作区新文件（`O_EXCL`，不覆盖），启用 `--files` 时自动发布为会话产物，发布失败给出警告并保留本地文件；`download`/`eval` 在 yolo 下仍要求审批。回归见[浏览器交付、隔离、取消测试](../internal/tools/browser/delivery_test.go)、[Web 产物自动发布](../internal/core/runtime/browser_artifact_test.go)和[策略测试](../internal/security/security_test.go)。

## 远程 MCP OAuth（2026-12-16）

- [x] 远程 MCP 授权按工作区隔离存储（0600 凭据、0700 目录）。实现 RFC 9728 受保护资源发现及 `WWW-Authenticate resource_metadata` 回退、RFC 8414/OIDC 授权服务器发现与 issuer 校验、动态客户端注册、PKCE S256、`resource` 绑定、过期前与 401 自动刷新重试、撤销后删除凭据，以及 `mote mcp login/logout/status`。模拟授权服务回归见 [OAuth 测试](../internal/mcp/oauth_test.go) 与 [CLI 参数/错误](../internal/cli/cli_test.go)。

## 出口策略与污点审批（2026-12-16）

- [x] Web 内容不可信边界。`web.allowed_domains`/`web.denied_domains` 对抓取、搜索和浏览器生效：`web_fetch`/`web_search` 在拨号、初始请求和每次重定向时校验并拒绝 URL 内嵌凭据；`browser` 在 `open` 前校验初始 URL，配置 allowlist 时传递 `--allowed-domains`（仅配置 deny 时只校验直接 `open` 的 URL）。轮次消费不可信工具输出后，后续执行或外部工具调用需重新审批，即使处于 `auto`/`yolo`。回归见[出口策略](../internal/security/egress_test.go)、[抓取与重定向](../internal/tools/web/egress_test.go)和[引擎污点审批](../internal/core/engine/taint_test.go)。

## 会话配置隔离（2026-12-16）

- [x] C06 恢复一致性。会话记录持久化模型、推理强度、禁用工具、计划草稿/任务/进入前模式和非隔离子代理原始授权范围；切换会话不再改写全局 provider profile 或凭据。凭据缺失时历史仍可打开，新轮次返回明确错误。独立工作树代理重启后明确拒绝续跑。[运行时设置隔离](../internal/core/runtime/session_settings_test.go)、[存储往返](../internal/store/session_settings_test.go)、[TUI 切换恢复](../internal/transport/tui/session_settings_test.go)、[headless](../internal/transport/headless/session_settings_test.go) 与 [ACP 恢复](../internal/transport/acp/session_test.go)均有回归。

## 带问题启动 TUI（2026-12-16）

- [x] C05 / S03 带问题启动。`mote "问题"` 打开 TUI 并按当前审批模式发送一次首条消息，回答后继续交互；`mote -- "…"` 可传入与子命令重名或以 `-` 开头的文本，已有子命令和 `-p` 单次输出保持优先。帮助和参数错误在创建运行时前返回。[CLI 参数测试](../internal/cli/tui_args_test.go)覆盖参数顺序、`--` 与错误路径，[TUI 首条消息测试](../internal/transport/tui/initial_prompt_test.go)覆盖只发送一次、计划模式拒绝写入和继续对话。

## CLI 与 Agent 对齐复核（2026-12-13）

复核基线 `14c765a`。Mote 已覆盖单轮脚本、交互式计划和审查、会话分支、同步委派与后台任务管理。后台任务已有结果回收与父子问答。12 月 15 日已完成独立工作树审查与合并，批量委派仍待扩展。未完成项见[开发路线图](runtime-roadmap.md)，[原里程碑](plans/2026-12-12-cli-tui-parity.md)保留历史设计。

### 比较范围

按本机版本核对入口与行为。Niya 和 Pi 以各自仓库的 README、CLI 文档和测试为依据，Codex 和 Claude Code 以本机帮助为依据。只在 Mote 上执行回归。各家参数、事件格式和权限语义不能直接互换。

| 参照版本 | 对照工作流 | Mote 当前边界 |
|---|---|---|
| Niya `6763b99` | `-p`、JSONL/RPC、子代理批量委派、等待、父子问答和 worktree 合并 | 支持单任务 `spawn_agent`、嵌套、profile、TUI 指导和停止。可等待、答复和继续同一子会话。Git 根目录下可写后台任务使用独立工作树 |
| Pi `8209929fb` | `--mode json/rpc`、最近会话、分支、扩展。核心将计划和子代理留给扩展 | 有 `rpc`、流式输出、插件和内置计划。按 ID 恢复和 fork 可用，缺按工作区继续最近会话。未承诺兼容 Pi RPC |
| Codex CLI `0.174.0` | `exec --json`、`exec review`、`resume --last`、`fork`、`agents` | `exec` 可用。事件流要传 `--output-format stream-json`，`--json` 返回单个对象。审查和子代理管理主要在 TUI |
| Claude Code `2.1.340` | `-p`、结构化输出、`--resume`、`--agent`、`--max-budget-usd`、`--worktree` | 有 `--output-schema`、`--session`、配置预算和子任务 profile。缺直接指定主代理、单次预算参数和主会话工作树启动选项 |

### 本次修复

- [x] C01 [脚本输入与权限](../internal/cli/schema_retry_test.go)覆盖已存 yolo → 单轮 plan → 恢复原模式。stdin 超过 2 MiB 或读取失败时停止，避免发送残缺任务。[参数测试](../internal/cli/headless_args_test.go)覆盖帮助顺序和超限。
- [x] C02 [会话切换](../internal/transport/tui/plan_test.go)恢复计划保护与进程内工具选择，fork 复制并隔离工具选择。[ACP](../internal/transport/acp/session_test.go)恢复实际模式。[引擎](../internal/core/engine/engine_test.go)统一拒绝 plan 回退。
- [x] C03 [权限写入](../internal/core/runtime/sessions_test.go)只更新模式与时间，写入失败不改变内存策略。不存在的会话不能预设权限。
- [x] C04 [后台代理](../internal/core/runtime/background_agent_test.go)创建前继承有效模式和模型，先登记取消再返回 ID，关闭时等待退出。后台不复用父轮次审批和问答回调。任务和代理的 list 输出完整 ID。
- [x] **P0 A01 共享预算与并发**。同步和后台后代共享费用上限和名额，默认最多 4 个活跃子代理。启用费用上限时串行发起模型请求，单次可能超额。[额度竞争、取消与失败](../internal/core/engine/budget_test.go)和 [SQLite 重启、并发上限](../internal/core/runtime/agent_budget_test.go)有回归。
- [x] **P0 A02 子任务生命周期**。删除空闲父会话时取消并等待后台后代，回收 shell 和浏览器，保留子会话历史。独立 fork 不受影响。[三层回收](../internal/core/runtime/agent_tree_test.go)使用本地浏览器替身。[引擎](../internal/core/engine/engine_test.go)覆盖启动时取消及空报告。[TUI 状态](../internal/transport/tui/commands_test.go)从持久化 trace 读取，缺失终态时显示 interrupted。
- [x] **P1 A03 后台结果与问答**。[模型工具](../internal/core/runtime/agent_tools.go)和 [TUI 命令](tui-commands.md#后台代理协作)支持查询、等待、父子问答、后续指令与取消。单次 CLI 拒绝后台委派。[运行时回归](../internal/core/runtime/agent_messages_test.go)覆盖完整对话、归属、重复答复、超时、终止和重启取回报告。[TUI 回归](../internal/transport/tui/agent_messages_test.go)覆盖忙时命令和会话切换。

### 工作树验收

- [x] **P1 A04 隔离写入**。[工作树回归](../internal/core/runtime/worktree_test.go)验证独立变更预览和显式合并。覆盖脏工作区、冲突、拒绝合并和清理失败。默认不得覆盖用户未提交文件。

回归入口为 `go test ./...`、`go test -race ./...` 和 `go vet ./...`。脚本可用临时 `MOTE_DATA_DIR` 与 `MOTE_CONFIG_DIR` 隔离本地数据。

## 历史工程验收

基线为 `c075e8b`，环境为 macOS arm64、Go 1.27.5。以下按原编号记录复现与修复，环境验收另列。历史审计可用 `git show 0065d3a:全盘工程化审计.md` 和 `git show fa14ad9:工程审计.md` 查阅。产品边界见[项目目标与架构](architecture.md)，当前配置与 HTTP 契约见[配置指南](configuration.md)和 [Web API](web-api.md)。

### 可重复的验证

| 基线观察 | 修复后断言 | 回归入口 |
|---|---|---|
| 工具内取消后只剩两条消息，重复成功调用耗尽步数，图片估算为零 | 批次结果配对，残缺分支补错误结果，无进展停止，图片计入预算 | [引擎测试](../internal/core/engine/engine_test.go) |
| 允许前缀覆盖后台、重定向和进程替换，分开的危险参数和解释器被自动允许 | 复杂命令及未知可执行程序进入审批 | [策略测试](../internal/security/security_test.go) |
| 外部 cwd 可用，子进程读到哨兵令牌，选 a 却提交了 a、b、c | 拒绝越界，过滤环境，仅提交 a，后台作业校验归属 | [命令和 Git](../internal/tools/coding/boundary_test.go) |
| 浏览器替身收到越界路径，返回 400000 字节 | 拒绝路径，限制输出，未配置出口隔离时阻止联网操作 | [浏览器替身](../internal/tools/browser/boundary_test.go) |
| 多词搜索失败、激活影响共享目录、重名覆盖、预览 UTF-8 损坏 | 搜索结果只进入本轮，拒绝覆盖，预览合法 | [工具目录](../internal/tools/boundary_test.go) |
| 子任务的 5 美元未计入父级，限制工具仍能写文件，计划事件缺轮次 | 汇总成本、执行白名单、验证模型和步数、关联嵌套事件 | [运行时](../internal/core/runtime/runtime_test.go)、[委派与脚本](../internal/core/runtime/contracts_test.go) |
| 4 MiB 请求返回 201，同键两次执行，回复未送达仍成功，重建后 520 条事件无法重放，删除返回 404 | 413、单次执行、409、重放完整、204，重开 SQLite 后恢复未领取任务 | [HTTP、WebSocket 和重启](../internal/transport/httpapi/server_test.go) |
| MCP 图片成为 JSON 字符串，重载失败删除旧工具 | 图片走附件，失败保留旧目录 | [MCP](../internal/mcp/manager_test.go) |
| 模拟上游收到旧参数，缓存和签名缺失，Schema 不可见且无重试 | 校验请求、流式签名、成本和一次纠错，标准输出仅含合规答案 | [模型](../internal/llm/contract_test.go)、[CLI](../internal/cli/schema_retry_test.go) |
| 第二条审批覆盖第一条，RPC 与 ACP 等待审批时关闭输入未退出 | 先进先出，EOF 释放回调 | [TUI](../internal/transport/tui/queue_test.go)、[stdio](../internal/transport/rpc/eof_test.go) |

### 验收边界

- [原生沙箱回归](../internal/sandbox/native_test.go)在 macOS arm64 和隔离的 Debian 12 arm64 虚拟机通过。实测修复了 Seatbelt 对共享临时目录的越界写入，以及 HOME 为符号链接时凭据目录可读写的问题。Linux 还验证了网络命名空间和文件描述符限制。Docker 默认环境曾拒绝创建命名空间，安装二进制本身不足以确认可用。
- Windows 不提供文件和网络隔离后端，且明确不计划实现（非目标）。原生 Windows 使用应用层策略与审批；`doctor`/`capabilities` 报告 `backend=none`，`no_network=true` 拒绝。需要 OS 级隔离时使用 WSL2 或容器。Windows CI 运行缺失后端降级/拒绝测试以及进程清理基础回归；Job Object 仅用于进程清理，不是沙箱。
- [真实浏览器脚本](../scripts/test-chrome.sh)在 macOS 使用独立配置的 Chrome 与 agent-browser 0.45.0，通过本地重定向、正文、截图和关闭测试。Seatbelt 限制客户端，Chrome 独立启动。直接从受限客户端派生桌面 Chrome 时创建套接字失败。生产出口、下载和托管浏览器仍需独立验证。
- Worker 保留进程内执行。两个服务曾能同时接管同一工作区与数据库，现由进程锁拒绝重复启动。一个令牌可访问实例内的全部会话。互不信任的用户必须隔离部署，详见[部署边界](configuration.md#执行环境与验收)。
- 复核更正：Anthropic 允许连续 user 消息，关键约束是工具调用和结果配对。基线已有 SQLite 消息、追踪、运行终态及子轮次自身的成本检查。原问题分别发生在运行态恢复和父级汇总。原有长输出预览也已限长。

## P0 数据完整性与安全边界

- [x] T01 取消时用独立限时上下文落结果，超预算补失败结果。崩溃、写入失败或分叉留下的缺口在构造历史时修复，避免重做副作用。
- [x] T02 允许规则检查命令词边界。后台、管道、重定向、展开、进程替换等复杂语法须审批。
- [x] T03 自动授权限制为简单命令及受限 Git 子命令。解释器、包装器和未知命令须审批，保留明确拒绝规则。
- [x] T04 Linux 只挂载运行依赖与声明目录，遮蔽敏感目录，隔离 PID/IPC，通过 prlimit 限制 CPU 时间、文件大小和文件描述符。见[沙箱测试](../internal/sandbox/sandbox_test.go)。
- [x] T05 默认 workspace-write 且 require=true。显式允许降级时记录告警，doctor 显示状态。
- [x] T06 Git 与浏览器 CLI 使用统一沙箱和进程组。
- [x] T07 命令和 stdio MCP 只继承基础环境，MCP 的 env 另行注入。
- [x] T08 JSON 默认上限 1 MiB，prompt 2 MiB，上传单独限制为 8 MiB。超限返回 413。
- [x] T09 单实例按秒限制普通和重操作请求，WebSocket 命令共用限额，最多 8 个并行执行槽。
- [x] T10 截图经过工作区临时文件和 os.Root 写入，限相对 PNG 路径、8 MiB、不覆盖已有文件。
- [x] T11 保留入口 URL 验证，eval 提醒网络与数据风险。默认拒绝未确认出口隔离的浏览器操作，外部出口策略由部署者实施。
- [x] T12 Shell 校验 cwd 的词法和实际路径，拒绝越界符号链接。
- [x] T13 模型与审批设置按会话选择，轮次捕获设置，子任务继承。审批模式、模型、推理强度、禁用工具、计划草稿和子代理授权范围均按会话持久化并隔离；凭据缺失时保留历史，新轮次明确报错。队列另存受理时的设置。
- [x] T14 延迟工具激活绑定当前轮次，退出后释放。下一轮可再次搜索。
- [x] T15 后台任务记录真实会话，跨会话读取和终止都会失败。
- [x] T16 保留字符串工具兼容接口，增加结构化图片输出。MCP 图片转附件，Anthropic 使用工具结果图片块，OpenAI 在连续工具结果之后发送图片。
- [x] T17 父轮次计入同步子任务用量，同步子任务受剩余预算约束。后台独立记账，见 A01。预算在模型调用间检查，单次请求仍可能超额。
- [x] T18 codemode 内部调用使用父轮次事件流和独立调用 ID。
- [x] T19 按原建议采用平台声明与 doctor 告警。Windows 明确不做原生沙箱；缺失后端时按应用层策略降级，`no_network=true` 拒绝。
- [x] T20 新建 broker 时清理空闲 15 分钟的对象，关闭时释放。HTTP 支持删除空闲会话，清理后台作业、授权和数据库记录。
- [x] T21 SQLite 持久化排队插话、交互事件与运行状态。插话与消息写入同事务出队。已启动轮次异常中断后标记 interrupted，待回复通道失效。
- [x] T22 内存热缓存 512 条，SQLite 每会话保留约 8192 条，SSE 与 WebSocket 均可跨重启补齐。日志有缺口时要求重新拉取。
- [x] T23 在单实例范围实现 Idempotency-Key、SQLite 持久队列、领取与续租、进程内后台 Worker。只恢复从未领取的任务。多进程独立部署仍按路线图跟踪。

## P1 正确性、成本与协议适配

- [x] T24 Anthropic 请求使用顶层 ephemeral 自动缓存。
- [x] T25 thinking_budget 开启带预算推理，保留流式签名和原始块顺序，支持 redacted_thinking。
- [x] T26 o1、o3、o4 系列使用 max_completion_tokens，省略 temperature，可配置 reasoning_effort。
- [x] T27 引擎共享 JSON Schema 校验与一次纠错。CLI、HTTP、RPC、ACP、Go 和 Python 可传入，OpenAI 对象 Schema 使用 response_format。
- [x] T28 估算包含系统提示、工具、图片与上次实际输入量，溢出压缩重试不占业务步。
- [x] T29 最近 12 次按工具名、确定性参数、结果及错误状态计算摘要，第四次相同即停止，覆盖成功与交替调用。
- [x] T30 MCP 候选连接与目录校验成功后整体替换，旧连接等待在途调用。运行时汇总重载错误，周期探活、失败重连，不自动重放工具调用。
- [x] T31 溢出预览按 UTF-8 边界截断。
- [x] T32 git_commit 默认只提交暂存区。显式 paths 只暂存并提交指定字面路径。
- [x] T33 计入缓存写入，未知模型使用保守估价，支持每个配置档覆盖单价。
- [x] T34 自定义 OpenAI 兼容端点可显式关闭密钥要求，同时省略 Bearer 头。
- [x] T35 父流收到同步子任务工具、用量、计划、通知及错误事件，附带子任务 ID、轮次和深度。
- [x] T36 子任务配置支持 model、allowed_tools、max_turns。工具目录和执行入口都检查白名单，零深度禁用委派，拒绝未知配置档。
- [x] T37 已核实为单工作区产品约束。同一实例下的磁盘、凭据和令牌共享。隔离租户需要独立部署。
- [x] T38 会话授权限定工具名和完全相同的参数，显式 ask、deny 和只读限制优先。
- [x] T39 多词搜索在名称与描述中逐词匹配。
- [x] T40 计划与提问事件关联轮次 ID。
- [x] T41 前台命令向结果、事件和追踪提供状态、退出码与超时信息，保留错误文本。
- [x] T42 Web 历史快照带游标和生成中的文本，从快照游标订阅并恢复待交互。
- [x] T43 HTTP 与 WebSocket 原子认领回复，实际送达才确认，冲突返回 409 或命令错误。
- [x] T44 TUI 交互按到达顺序排队，显示等待数，退出取消等待。
- [x] T45 TUI 显式命令复用有界、可取消的平台 Shell 执行层。
- [x] T46 RPC 与 ACP 在 EOF 后先取消连接上下文再等待并发请求。
- [x] T47 工具注册拒绝同名覆盖，内置工具检查冲突，扩展按所有权替换。
- [x] T48 浏览器 stdout/stderr 合计限制 256 KiB，超限标记截断。

## P2 工程质量

- [x] Q01 引擎只依赖 Hooks 接口，会话删除和浏览器、命令、授权清理集中在 Runtime。
- [x] Q02 风险、工具状态、轮次状态和终止原因使用命名类型与[枚举校验](../internal/protocol/enums_test.go)。注册和策略拒绝未知风险，上游未知终止原因映射为 other。
- [x] Q03 保持事件信封，正文、用量和工具起止事件使用[类型化构造函数](../internal/protocol/payload.go)，TUI 复用正文样例。扩展事件仍可使用动态字段。
- [x] Q04 [Engine](../internal/core/engine) 按轮次、工具门禁、上下文和分支拆分。[HTTP](../internal/transport/httpapi) 分离事件分发、会话、交互、轮次与流传输。
- [x] Q05 扩大 errcheck 至存储、引擎、Web、浏览器和进程等生产代码。并发测试发现连接池四条连接中三条没有忙等待和外键约束，已改为逐连接设置，并验证八会话写入与重放。
- [x] Q06 [Lint 配置](../.golangci.yml) 在 SA 系列外新增 S1000、S1002、S1011、S1030、QF1003 和 ST1012。
- [x] Q07 [CI](../.github/workflows/ci.yml) 缓存固定版本 lint，拆分快检、race、SDK 与 Linux 原生沙箱任务。
- [x] Q08 [本地 MCP 服务](../internal/mcp/integration_test.go)覆盖连接、调用、延迟激活、取消、重载成功与回滚、关闭。
- [x] Q09 [浏览器生命周期](../internal/tools/browser/lifecycle_test.go)覆盖命令失败、取消、超时和关闭，保留取消原因。
- [x] Q10 [Web 回归](../internal/tools/web/web_test.go)覆盖四个搜索提供方。修复非成功状态、超限和错误 JSON 被当作结果返回。
- [x] Q11 [RPC、ACP 和 headless](../internal/transport/rpc/eof_test.go)共享模型及持久化断言，[TUI](../internal/transport/tui/queue_test.go)校验按键审批顺序与正文显示。
- [x] Q12 [Python SDK](../sdk/python/tests/test_http.py)用本地模型服务覆盖并发执行、审批与拒绝、取消、错误、文件、重启与重复启动。
- [x] Q13 [Shell 测试](../internal/tools/coding/shell_test.go)以完成通知替代轮询，缩短后台超时，保留真实前台超时。

## P3 洁净度

- [x] Q14 删除未使用的 WithSessionID，会话身份由 turnContext 传递。
- [x] Q15 标注 tool_call_progress、subagent_update 和 audit 为预留事件。
- [x] Q17 删除重复编号注释，拆分执行与工具生命周期。
- [x] Q18 [引擎回归](../internal/core/engine/engine_test.go)覆盖嵌套参数、审计、追踪、长输出、错误及跨分片正文和思考流。原始会话和产物仍需按敏感数据保护。

## 长期候选能力（未排期）

以下为历史评审的候选方向。worktree 已纳入 A04。其余项目需结合具体工作流评估，暂不作为 CLI 里程碑验收条件。

| 能力域 | review 说法 | 核实结果 |
|---|---|---|
| 代码理解与编辑 | 缺 LSP、Tree-sitter/AST、多文件原子 Patch/Unified Diff、Git worktree/PR | 已支持文本补丁、冲突检测和 Git 工作树。LSP、AST、PR 自动化留待评估 |
| 终端与执行 | 缺 PTY、实时 stdout/stderr 流式推送、Windows 原生沙箱 | 已支持 Unix PTY 和实时输出。Windows 原生沙箱明确不做（非目标）；Windows 原生 ConPTY 未实现、未排期 |
| 记忆与检索 | 缺跨会话长期记忆、语义/混合索引 | 只有会话内 SQLite 历史 + 压缩摘要；`tool_search` 已支持多词匹配与授权范围内的 BM25 排序 |
| MCP 与扩展 | 缺 Resources/Prompts/Roots/Sampling/Elicitation、`tools/list_changed`、OAuth 2.1、插件 Manifest/权限/版本 | 已支持远程 OAuth 2.1（发现、动态客户端注册、PKCE、资源绑定、续期与撤销）及按工作区凭据存储；工具仍只做 `ListTools` 和静态 Header；插件只有 JS/TS 文件与 `PluginInfo` |
| 多模态与业务闭环 | 缺通用资源块；缺内置 DOCX/XLSX/PPTX/PDF 解析；缺浏览器人工接管；缺定时任务 | 工具已支持文本与图片；Go 侧无 Office 解析；浏览器在会话删除、运行时关闭、任务取消/超时和启动遗留目录清理中回收，人工接管仍缺；无调度器 |
| 模型与可观测性 | 缺 Gemini/Bedrock/Vertex、OTel/Prometheus、多租户/RBAC/审计导出 | Provider 只有 Anthropic/DeepSeek/OpenAI-compatible；已有单实例 Prometheus 指标，缺少 OTel；`mote serve` 仍无租户/RBAC，独立 `platform/gateway` 已提供基础多租户控制面；Go SDK 已支持会话、回退和产物 |

补充说明：

- `examples/office/server.py` 并非只能处理 CSV：它以 CSV 为输入生成 XLSX 和 DOCX，并已补充通用 DOCX、PPTX 与 PNG 图表生成。review 说“仅有一个 CSV 示例”在“示例数量”上成立，但低估了示例能力；真正缺的是 Go 内置的 Office 文档解析/预览。
- `mote serve` 的多租户/工作区隔离是已声明的部署边界（README 和运行时路线图写明“一个实例、一个受信任工作区”“Sessions share a workspace”），不是隐藏缺陷；独立控制面 `platform/gateway` 提供基础多租户/RBAC/对象存储，真实容器与出口策略等仍待部署验收，见[多租户网关](gateway.md)。

## 历史审计已关闭项

以下 `全盘工程化审计.md`（`fa14ad9` 基线）条目经当前代码/测试复核已关闭或不再适用，不再作为 TODO 跟踪：

- P0-01 配置根/工作区冲突：`config.Load` 使用 `checkWorkspace`，未知键由 `RejectUnknownMembers` 拒绝。
- P0-02/P0-03 文件工具执行边界与写前日志：`internal/workspace` + `os.OpenRoot` + `Journal` 已覆盖读写、搜索、移动和快照。
- P0-04 回退：`Rewind` 使用会话互斥、冲突检测、权限恢复和部分进度返回；HTTP/RPC/CLI 均携带 `restored_files`。
- P0-05/P0-07 会话工作区归属与分支完整性：SQLite 按 workspace 限定；`branch` 校验 `SessionID`、断链和循环。
- P1-01/P1-02/P1-03/P1-07 `EnsureSession` 错误、轮次收尾、取消映射、会话互斥：当前实现已统一。
- P1-04/P1-05 压缩错误与内容保留：`compact` 返回错误，转录保留工具调用/结果，`transcriptTail` 处理 UTF-8。
- P1-10 Reload 禁用标志：`Runtime.Reload` 已读取 `disableTools`/`disableMCP`。
- P1-14 显式审批：`PolicyEngine.EvaluateTool` 先检查 ask 规则，再考虑 `SkipConfirmation`。
- P1-22/P1-23 HTTP 解码/编码与 URL 凭据：`writeJSON` 处理编码错误，认证只接受 Authorization/一次性 WS ticket。
- P1-25/P1-26/P1-27 流校验、headless 最终文本、JSON Schema：Provider 拒绝不完整流/坏参数，headless 收集最终文本并做真实 Schema 校验。
- P2-01/P2-08/P2-10/P2-11/P2-12/P2-13 依赖测试、CI 格式、fail-fast、Python 类型、配置严格解码、引用校验：已修正。
- P2-14/P2-15/P2-16 测试断言：当前 HTTP/Runtime 测试已校验工具结果、副作用和并发重载错误。
- P3-03/P3-04/P3-07/P3-08/P3-09 事件字面值、信任注释、pyc 跟踪、临时文件清理、搜索错误：已修正。
- D01-D22 文档对齐：随文档刷新和原始草案清理关闭；当前文档引用由 CI 校验。

## Manus 与 ChatGPT 能力对照

以下是早期产品方向与优先级设想。实际交付范围见[架构](architecture.md)。

| 参考能力 | 在 Mote 中的归属 | 交付顺序 |
|---|---|---|
| ChatGPT 后台任务、Manus Cloud Computer | **核心运行时**保存任务状态、审批、预算、执行记录和稳定的任务 ID。**独立 worker**承接长时间执行，调度器按计划或事件入队，通知交给外部集成。TUI 可按 ID 查看或取消。 | P0 先做到结束浏览器连接后任务继续、重连可见、可取消，且重启后能查询终态。P1 加计划任务和事件触发。 [ChatGPT Scheduled Tasks](https://help.openai.com/en/articles/10291617-scheduled-tasks-in-chatgpt)、[Manus 功能](https://manus.im/features) |
| ChatGPT Canvas | **核心契约**保存可寻址产物、修订和补丁，支持并发修改检测。**Web 前端**提供 Markdown、代码和 Diff 的并列视图、选区编辑及版本恢复。TUI 用已有 Diff 和编辑器入口。特定文档类型的生成、转换和预览可由工具插件扩展。 | P0 先建产物契约。P1 做可编辑 Markdown/代码产物，P2 再评估实时多人协作和复杂排版。 [OpenAI Canvas](https://academy.openai.com/public/clubs/work-users-ynjqu/resources/canvas) |
| ChatGPT Agent 浏览器、Manus Browser Operator | **核心工具接口**承载会话身份、授权、取消、接管和产物。**浏览器 worker**可使用不同后端，个人标签页接管需要用户主动连接的桌面或浏览器扩展。搜索、抓取和浏览器控制各自保留适用入口。 | P1 先隔离并回收浏览器会话，再交付截图、下载和临时用户接管。P2 评估本机标签页连接。 [ChatGPT agent](https://openai.com/index/introducing-chatgpt-agent/)、[Manus 功能](https://manus.im/features) |
| Manus Wide Research、ChatGPT 联网研究 | **核心执行能力**提供有限的并发子任务、总预算、取消、来源记录和可复现产物。研究拆解、事实核对和报告模板适合 **技能**，搜索服务和数据库适合 **工具或 MCP**。 | P1 先做保留 URL、标题和访问时间的引用记录，P2 再启用带并发上限的批量研究。 [Manus Wide Research](https://help.manus.im/en/articles/11960169-what-is-wide-research) |
| 办公自动化与项目知识 | **技能**声明何时使用工作流和如何验收。**工具或独立文档服务**生成 DOCX/XLSX/PPTX/PDF。**MCP**接入有独立身份授权的办公应用。项目资料归工作区，模型按任务检索。 | P1 先交付办公文件闭环和少量明确授权的连接器。P2 再加项目检索、版本化模板和团队共享。 |

首批产品验收用两条工作流。Web 用户提交一个生成报告的任务，离开页面后能找回审批、进度和版本化产物。TUI 用户在同一套引擎上修改仓库，能查看计划、Diff 和测试结果，并从已有会话继续。
