# Mote 踩坑记录与硬不变量

本文件只保留**代码无法一目了然、但一旦违背就会引入真实安全漏洞或回归**的踩坑经验与硬边界。修改对应模块前请先核对。

---

## 1. 安全、污点与 OS 沙箱

- **`.git` 元数据在 `auto` 与 `plan` 下是硬拒绝边界**：在默认的 `auto` 与只读 `plan` 模式下，直接写工具（含符号链接、worktree `.git` 指针文件）和 Shell 写入（重定向、`tee`、`sed -i`、`perl -pi`、`cp/mv/rm`、修改配置的 `git config`、解释器写入、`sh -c` 嵌套）指向 `.git` 都必须直接拒绝且不进入审批；OS 沙箱在 `workspace-write` 下同时把 `.git/config`、`.git/config.worktree`、`.git/hooks`（在 Linux `bwrap` 中即使初始不存在也以只读 tmpfs 占位防新建）设只读并保护 `~/.gitconfig` / `~/.config/git`。只读查询（`git status`、`git config --list` 等）放行。
- **macOS Seatbelt 的四个隐坑**：
  1. `workspace-write` 下允许系统 `/tmp`（`/private/tmp`）写入以对齐 Linux `bwrap` 的 `/tmp` tmpfs（`read-only` 仍禁止），但 `TMPDIR` 与 `GOCACHE` 默认仍重定向到按工作区哈希隔离的 `runtime/cache/ws/<hash>/{tmp,go-build}`（防止跨工作区构建缓存投毒）。
  2. `HOME` 为符号链接时若未先 `EvalSymlinks`，凭据目录保护可能被绕过。
  3. 不能在 Seatbelt 受限子进程内直接派生桌面 Chrome（Unix socket 路径长度超限 + Seatbelt 拦截）；`scripts/test-chrome.sh` 需用短路径 `HOME` 且 Chrome 独立启动，客户端在 Seatbelt 内通过 CDP 连接。
  4. `workspace-write` 允许 `/dev/ptmx` 与 `/dev/ttys[0-9]+` 写入以支持交互式 PTY 工具，意味着沙箱内进程理论上可向宿主机其他用户 TTY 写入 ANSI/OSC 序列；`read-only` 模式严禁放开 `/dev/ptmx`。代理环境变量含内嵌凭据（`http://user:pass@proxy`）时默认过滤不透传给子进程。
- **Linux `bwrap` 与容器**：宿主机/镜像装了 `bwrap` 不等于可用，Docker 默认 seccomp / 非特权容器常拒绝创建 user namespace；验收必须在目标环境跑 `MOTE_REQUIRE_NATIVE=1 go test -count=1 -v ./internal/sandbox`。`sandbox.require=true` 且后端不可用时必须拒绝受保护命令；`no_network=true` 必须有真实后端。
- **Windows 明确不做原生 OS 沙箱（非目标）**：原生 Windows 上报 `backend=none`，走应用层策略与审批，`no_network=true` 直接拒绝；`sandbox.require=true` 在原生 Windows 上豁免硬阻断（仅记录非原生降级），Job Object 只负责进程树清理，不是文件/网络沙箱。
- **`permissions.allow_private_net` 默认 `false`**：拦截回环、RFC1918 私网与 `169.254.169.254` 元数据地址（`browser` 连接自身托管的本机 CDP 端口除外）。序列化配置时必须显式保留 `false`，**绝不允许单次工具参数覆盖宿主私网授权**。
- **外网域名规则与重定向**：`web.allowed_domains` / `denied_domains` 必须在初始请求、DNS 拨号前和每次重定向时校验，并拒绝 URL 内嵌凭据；`browser` 仅配 `denied_domains` 时只校验 `open` 初始 URL，配置 `allowed_domains` 才会向 `agent-browser` 传 `--allowed-domains`。
- **污点（Taint）审批精细规则**：
  - 不可信输出进入轮次后，`auto` 模式下外发/变更型外部工具与具网络出口或敏感环境变量访问的 Shell 需重审；沙箱内纯本地校验命令（如 `go test`/`pytest`）或 `sandbox.no_network=true` 的非敏感本地命令不阻塞。
  - `auto` 且未开启私网访问时，本轮内置搜索返回的 HTTPS 原链接（无查询串、片段、凭据或显式端口）可免污点重审。所有候选必须命中，显式策略和网络检查仍生效。链接不授予整站权限。
  - `web_fetch` 与 `browser(action="open")` 会话持续授权均按 **origin**（scheme+host+port）作用域隔离，放行同源后自动排空同源排队审批，跨到新 origin 仍重审。
  - `web_search` 与 `browser` 只读观察动作（`snapshot`/`get_text`/`diff`/`tabs`/`console`/`network`/`screenshot`）**免重复弹窗**，但输出仍包裹 `<untrusted-data>`（并转义内部闭合标签）且**维持轮次污点标记**。
  - 显式 `ReadOnlyHint=true` 且 `require_confirmation: false` 的 MCP 工具不追加 taint 审批，但同样维持污点包裹。
  - 用户/配置目录和受信任工作区的技能资源（`read_skill_resource`）不标记污点，但后续执行脚本仍走 Shell 策略与沙箱。
- **`yolo` 完全宿主访问模式（`--yolo` / `--dangerously-skip-permissions`）**：`auto` 与 `plan` 严格保留敏感路径（`.env`/凭据）、访问凭据命令、`browser eval/download`、保护路径与工作区边界（其中 `ask_rule`/`sensitive_path`/`sensitive_command` 在 `auto` 下不可被会话持续授权绕过，且 `browser:origin:<origin>` 仅豁免同源 `open`，绝不顺带豁免 `eval`/`download`）。而在显式开启 `yolo` 模式时，对齐 Claude Code `bypassPermissions`：免除上述全部审批、默认绕过 OS 沙箱（除非显式配置 `sandbox.no_network=true`）、透传宿主完整环境变量并放开工作区外路径读写（`<data_dir>/tool-output` 只读溢出目录除外），**仅保留毁灭性系统抹除黑名单（如 `rm -rf /`、`mkfs.`）与用户显式配置的 `deny`/`ask` 规则**。
- **流式脱敏熔断**：文本流与思考流分别缓冲疑似凭据片段，待判定内容超过 `16 KiB` 时停止该通道输出，防止长秘钥绕过缓冲。

---

## 2. 引擎、LLM 与上下文恢复

- **截断工具参数检测必须检查底层 `Err`**：`llm.InvalidToolArgsError.Error()` **不包含**底层 JSON 解析错误 `e.Err.Error()`；判断是否为输出截断导致的坏 JSON（`truncated_tool_args_retry`）必须直接检查 `toolErr.Err`（EOF / unexpected end / unterminated string）。
- **Tool Call / Tool Result 严格配对不变量**：Anthropic 与 OpenAI 都会拒绝孤立的 `tool_use`；取消、进程崩溃、写入失败或分支分叉留下的缺口必须在组装历史时补齐合成错误 `tool_result`，且取消流式轮次时要保留已输出的 assistant 文本（使用独立限时上下文落库）。
- **DeepSeek 高推理模式预算陷阱**：high 推理级别极易在发出 tool call 前耗尽低 `max_tokens`，因此 DeepSeek 内置 profile 默认 `max_tokens=65536`（其他内置 32768），`agent.max_output_tokens_boost` 默认 `8192`。若某次截断**只产生了思考内容而无正文/工具调用**，禁止写入空 assistant 消息，应以精简提示续跑；提升 `max_tokens` 若被上游模型上限拒绝，需自动回退原预算重试一次。
- **三级 413 上下文溢出恢复顺序不可颠倒**：命中 `context_length_exceeded` / 413 时依次执行：
  1. `overflow_prune_retry`：就地激进裁剪最旧大工具输出（不额外调模型）；
  2. `overflow_compact_retry`：结构化自动压缩；
  3. `overflow_compact_halved_retry`：压缩输入本身超限时按折半字符预算重试压缩。
  - 压缩摘要失败**绝不能静默回退到本地截断摘要**，连续达到 `compact_max_failures`（默认 3）必须熔断报错。
- **Prompt KV Cache 稳定性**：System 提示拆为稳定前缀（身份、生成式 `<tools>`/`<tool_rules>`、`system_prompt_file`）与动态块（`<runtime_environment>`、`<project_instructions>`、`<personal_memory>`、`<skills>`）；内置工具稳定排序在前，插件/MCP 与按需激活的 deferred 工具追加在后；Anthropic 在稳定前缀末尾放置缓存断点。不要把易变运行时状态、时间戳或非确定性 map 遍历顺序塞进稳定前缀。
- **`FileStateCache` 同步陷阱**：引擎强制对已有文件先读后改并检测外部并发修改；`Rewind`（含 `/undo`、`/redo`）、`ApplyReviewed` 以及 `after_tool` 命令钩子（如自动格式化器）修改磁盘后**必须同步更新或删除 `FileStateCache` 条目**，否则后续合法编辑会误报外部修改冲突。
- **`/goal` 抗压缩漂移**：`contextCheckpoint` 必须通过 `GoalLedgerSummary` 回调把活跃目标与验收命令重注为 `[Active Goal Ledger]`，否则跨轮压缩后模型会遗忘长期目标或提前宣布完成。
- **Unicode Token 估算**：禁止退回“字节数 / 4”，中文 CJK 与图片会严重低估；保持按字符类别加权 + 图片固定预算 + 上次实际 `input_tokens` 有界校准。
- **仅活动注册表含 `tool_search` 时生成检索说明**：自定义工具过滤（如会话禁用列表或 subagent 白名单）必须始终作用于最终下发给模型的 Schema，防止 `tool_search` 绕过权限激活禁用工具。

---

## 3. 存储、队列、会话与多租户网关

- **SQLite 连接池 PRAGMA 陷阱**：历史上曾出现连接池 4 条连接里 3 条没有 `busy_timeout` 和 `foreign_keys`，导致并发写 `SQLITE_BUSY` 或外键失效。所有连接级 PRAGMA 必须在**每条新建连接**上初始化，不能只在库打开时执行一次。
- **单工作区排他进程锁**：`mote serve` 在 SQLite 旁按工作区路径获取排他 `flock` 后才启动队列恢复，防止两个服务进程同时接管同一工作区与数据库。
- **队列 `revision` 与 `promoted_id` / `user_message_id` 契约**：
  - `PATCH /queue/{itemID}` 的 `expected_revision`（含显式 `0`）必须与存储写入原子比对，版本读取失败绝不能静默解释为 `0`。
  - HTTP 持久化排队轮次晋升时，先发 `queue_update`（`promoted_id == 新 turn_id`），再发 `turn_start`（带 `user_message_id`）。注意插件 `user_prompt` 钩子可在 `turn_start` **之后**拒绝输入，因此只有持久历史才能确认用户消息已落库。
  - 会话型 follow-up 只在上一轮**成功结束**后自动消费，失败/取消后保留但不自动运行；已领取的持久化轮次进程中断后记为 `interrupted`，**禁止自动重放**以免重复执行工具副作用。
  - **末步 steer 遗留与 `SubmitStartOrSteer` 竞态**：引擎在无工具调用准备退出轮次循环前必须检查待处理 `PendingSteers` 并续跑下一步，否则流式回复末期到达的 steer 会滞留队列既不执行也不入历史；TUI 忙碌态调用 `SubmitStartOrSteer` 若恰逢上一轮刚释放锁而返回 `Outcome == "started"`，必须立即 `FinishTurn` 释放误占锁并转入 follow-up 队列，防止会话卡死在忙碌态。
- **会话设置严格隔离**：切换会话的模型、推理强度、审批模式、禁用工具、计划草稿与非隔离子代理授权范围均按会话持久化，**绝不能改写全局 provider profile 或凭据**。
- **多租户网关（`platform/gateway`）数据安全防线**：
  - 创建会话必须传 `If-None-Match: *` 并校验 worker 返回 `Mote-Session-Created: true`，防止重名会话覆盖其他用户已有会话。
  - Fork 必须先预留配额并登记归属；幂等重试不得重复扣减每日提示配额，worker 返回非 2xx 时回滚本次计数。
  - `DELETE` 会话若对象存储清理失败必须返回 `503 cleanup_pending` 并保留待清理记录供重试，不可静默忽略。
  - 跨租户访问返回 `403`，跨账号访问同工作区他人会话返回 `404`（不泄露存在性）。

---

## 4. 子代理、浏览器与托管运行环境

- **独立工作树子代理约束**：
  - 仅在工作区根目录存在 `.git` 时为可写后台任务创建 detached HEAD 工作树（不含父目录未提交改动）；无 `.git` 降为只读；隔离代理**不继承**父目录绑定的插件、MCP 或 `codemode`。
  - 合并前按文件校验父目录原始内容，任一冲突整批拒绝；独立工作树的临时目录与私有工具目录**不跨重启恢复**（重启后明确拒绝续跑，需重新委派）。
- **浏览器进程与测试时序陷阱**：
  - 取消/超时必须杀整个进程组（`internal/proc`）；取消测试必须**等待子进程 PID 就绪后再 cancel**，不可依赖拍脑袋的 `250ms` 睡眠。
  - 持久 Chrome Profile（`--restore`）跨工作区共用 Cookie/站点存储，需隔离账号时指定独立绝对路径 `web.browser_profile_dir`；启动时自动清理超过 1 小时的遗留 `.mote-screen-*` / `.mote-download-*`；截图与下载用 `O_EXCL` 仅创建新文件。
  - `action="handoff"` 依赖交互式 ask 通道，非交互模式（headless / 后台子代理）必须拒绝。
- **共享 Python/Node 运行环境（`internal/runtimeenv`）**：
  - Python 依赖校验（安装后及缓存命中）必须使用 `python -I` 隔离解释器加 `importlib.util.find_spec`（注意包名映射：`python-docx`→`docx`、`python-pptx`→`pptx`、`Pillow`→`PIL`）；发现共享环境损坏时**返回错误但绝不自动清空目录**。
  - Node 仅在宿主同时具备 `node` 与 `npm` 时准备并校验包清单，缺少时保持可选且不标记就绪。
  - `rpc` 与 `acp` 不主动后台触发环境准备，仅复用已有环境；`MOTE_DISABLE_RUNTIME_ENV=1` 关闭自动准备。
- **双层记忆隔离与防泄露**：全局个人记忆 `~/.config/mote/memories.json`（`scope="user"`，与 MoteBench 共享 schema）与项目级隔离记忆 `~/.config/mote/projects/<slug>-<hash>/memories.json`（`scope="project"`，按符号链接展开后的 Git 主仓根归一化以便同一仓库不同 worktree 共享且不污染工作区 Git）均使用 `0600` 权限、单条上限 500 字符、每层动态提示注入上限 30 条 / 4 KiB，并自动拦截疑似 API Key / Token / 密码 / 验证码文本。

---

## 5. TUI 与跨平台终端

- **终端字符宽度硬规则（Mote & Ris 共享）**：行首状态/思考图标**严禁使用 `EAW=A` 模糊宽度字符**（如 `◈`、`★`、`☆`、`◆`、`▶`）和多码点组合 Emoji，且单行行首最多一个 1-cell 图标（思考用 `✧`/`✦`），避免 CJK 终端错位撕裂。运行中 spinner 统一使用满 4 行 8 点盲文 `⣾ ⣷ ⣯ ⣟ ⡿ ⢿ ⣻ ⣽`（空白点位沿外圈顺时针轮转，顺序严格不可打乱；禁用仅占上 3 行的 6 点盲文 `⠋..⠏`，否则视觉重心偏高于 ASCII 字符）。
- **Windows 原生 CMD / conhost**：无 bracketed paste（靠剪贴板前缀 + 间隔识别多行粘贴并吞掉 CRLF 额外 LF）；`Ctrl+C` 可能以控制台信号到达，必须转成 TUI 取消键而非跳过终端恢复直接强杀进程。
- **OSC 7501 状态协议**：仅在直连 Rex 窗格（无 `TMUX`/`STY` 且 `REX_BLOCK` 以 `block:` 开头）自动开启，`-p`/`run`/`rpc`/`acp`/`serve` 绝不输出该转义序列。
- **TUI 排队消息、多行粘贴与启动 Banner**：
  - `EventSteerInjected` 必须在 TUI 中先刷新思考/正文流再以 `entryUser` 写入实时历史，且会话重载（`internal/transport/tui/session_view.go`）必须去除 `[User Steer] ` 前缀并保留完整多行正文（禁止用 `oneLine` 拍平），否则排队/steer 消息会从实时屏幕消失或丢失多行展开；待发队列展示在思考行之下、输入框之上（每条一行，行首使用 1-cell `EAW=N` 的 `▸`），不用尾部 toast 替代。
  - `tea.PasteMsg` 交给 `bubbles/textarea` 前必须先把 `\r\n` 和 `\r` 规范化为 `\n`，否则内置 sanitizer 会将 CRLF 拆成双换行。
  - 启动 Banner 仅在无对话消息且非运行态时显示，发送首条消息或恢复非空会话后自动隐藏。
