# Mote TUI 命令与附件

本文档对应 `mote` 交互式 TUI。命令只在单行输入以 `/` 开头时触发；`@path` 和图片附件会随下一次普通 prompt 发送。

## 启动

- `mote` 打开 TUI 等待输入。
- `mote "检查当前项目"` 打开 TUI，并按当前审批模式自动发送一次首条消息；回答后继续交互。
- `mote -- "doctor"` 或 `mote -- "--help"` 传入与子命令重名或以 `-` 开头的文本。已有子命令仍优先解析；`mote -p "…"` 保持单次输出并退出。
- 可用 `mote tui --session ID "继续检查"` 在恢复的会话中发送首条消息。

## 帮助、上下文与项目初始化

输入 `/` 查看补全，`/help` 浏览分组和快捷键。用 `/help coding` 查看一组命令，或用 `/help init` 查看单个命令的用法；`/help agents`、`/help tasks` 与 `/help context` 提供对应主题的详细用法。可选分组为 `sessions`、`coding`、`models`、`extensions`、`system` 和 `shortcuts`。有自定义或插件命令时也可查看 `/help custom`。

`/context` 估算下一轮加入新问题之前的输入量，按指令、工具定义、对话和工具结果分列。估算使用当前分支压缩后的历史和会话启用的工具，采用按字符类别加权的 Unicode 估算（ASCII 约 4 字符 1 token，CJK 等非 ASCII 按 rune 计权，图片按张固定预算且不计 base64 字符），并用 Provider 返回的实际输入 token 做有界校准；估算只用于阈值与展示，不替代真实 usage 计费。窗口来自模型配置，未知时不显示百分比。图片、中文和临时工具仍可能使实际用量与估算有差异。查看累计用量、缓存命中与成本用 `/status`，压缩历史用 `/compact`。

1. 运行 `/init` 预览工作区根目录 `AGENTS.md` 的差异。Mote 在本地检查常见目录、指令文件、Go、Rust、Python 项目标记和 package.json 脚本名，不调用模型或执行项目脚本。
2. 核对建议的命令，使用 `/init apply` 确认写入，或 `/init cancel` 丢弃。已有文件保留标记区外的内容，后续只更新 `<!-- mote:init -->` 与 `<!-- /mote:init -->` 之间的区块。请将长期保留的手写规则放在区块外。
3. 只读模式禁止写入。预览后若目标文件被修改，请重新运行 `/init`。写入记录可在 `/changes` 查看。受信任工作区会刷新项目指令，未受信任时仅保存文件，详见[信任与配置](configuration.md)。

## 权限模式

审批模式只有两种，`Shift+Tab` 在它们之间切换；默认 `auto`。`plan` 是 `/plan` 与 `/review` 使用的只读边界，不参与审批模式循环。

| 模式 | 行为 |
|---|---|
| `auto` | 默认。自动放行读、工作区内写、系统临时目录新建文件和普通 Shell 命令（含 `&&`、管道、`cd`、`sed`、解释器脚本）；写入工作区外已有路径、敏感文件、破坏性命令、凭据访问和显式 ask 规则需要审批；`.git` 元数据写入硬拒绝。 |
| `yolo` | 跳过常规文件和命令审批（也不对不可信输出后的调用重新审批）；显式 deny/ask、protected path、`.git` 元数据硬拒绝（`.git/config`、`.git/hooks` 等）、危险命令黑名单、敏感文件与凭据访问命令、`browser eval/download` 仍拦截或要求确认。 |
| `plan` | 只读边界：写和执行直接拒绝。由 `/plan`、`/review` 进入，`/plan off` 或 `/plan approve` 恢复到进入前的 `auto` 或 `yolo`。 |

不保留别名：`auto-edit`、`read-only`、`full-auto` 等旧名会报 invalid mode。模式随会话保存。用 `mote tui --session ID` 启动会加载当前分支。显式传入 `--approval` 会更新该会话模式，已处于 plan 的会话需先用 `/plan off` 退出。计划草稿、任务清单和进入计划前的权限模式也会按会话保存，重启或切换回来后可继续查看和退出到原模式。

`mote -p --session ID --approval plan "检查改动"` 对已有会话只覆盖本轮，下一轮恢复保存的模式。已保存的 plan 不能通过单轮参数放宽。新建会话以启动模式为初始值。

审批弹窗显示结构化策略来源（Policy stage，如 `sensitive_path`、`ask_rule`、`destructive_command` 与命中规则）、原因与 diff / 参数；`v` 切换全屏查看长 diff 或长命令，`PgUp`/`PgDn` 滚动，`y` / `a` / `n` / `f` 键位与语义保持不变。

## 底部状态栏

TUI 底部使用统一的一行状态栏，左侧显示会话身份与运行状态，右侧显示上下文与 token 遥测：

```text
● auto · deepseek-flash:high · …/code/mote (main) · 2 bg · 1 sub     ctx 12% · ↑12k ↓3.4k tok
```

- 左侧依次为审批模式（`auto` 品牌色、`yolo` 警告色、`plan` 信息色）、模型与推理强度、缩短后的工作区路径（完整布局最多 28 列、紧凑布局 16 列，必要时缩短为 `…/上级/目录` 或 `…/目录`）、当前 Git 分支，以及可选徽标：活跃目标循环 `goal X/Y`、运行中的后台任务 `N bg`、运行中的子代理 `N sub`、等待回答的 `N agent?`（警告色）。
- 右侧在有模型上下文窗口时显示 `ctx N%`（70% 起警告色、90% 起错误色），并显示本轮会话累计输入 / 输出 token（紧凑记法，如 `↑12k ↓3.4k tok`）。页脚不再重复品牌，也不显示费用；累计用量、成本与缓存命中用 `/status` 查看。
- 状态栏始终保持单行不换行，窄终端按固定顺序降级：先移除提示文本（宿主提供时），再缩短路径并移除分支，随后移除徽标与 token 用量，仅保留模式与模型；最终仍超宽时按显示宽度截断。
- 回归见 [状态栏测试](../internal/transport/tui/statusline_test.go)。

## 快捷键

| 按键 | 行为 |
|---|---|
| `Enter` | 发送、接受补全；运行中插话（Steer） |
| `Tab`（运行中） | 将当前输入排队为 follow-up（等同 `/queue <prompt>`） |
| `Ctrl+J` / `Alt+Enter` / `Ctrl+Enter` | 插入换行 |
| `Esc` / `Ctrl+C` | 中断当前轮次；`Ctrl+C` 还会清空草稿，再按退出 |
| `PgUp` / `PgDn` / `Home` / `End` | 滚动 transcript |
| `Tab` | 补全 `/` 命令或 `@` 文件路径 |
| `Shift+Tab` | 在 `auto` / `yolo` 审批模式间切换 |
| `Ctrl+O` / `Ctrl+T` | 展开或折叠输出 / 切换思考内容可见性 |
| `Ctrl+V` / `Alt+V` | 粘贴剪贴板图片（Windows 使用 `Alt+V`） |
| `↑` / `↓` | 在多行输入中移动；首行 / 末行时浏览输入历史 |
| `Ctrl+P` / `Ctrl+N` | 上一条 / 下一条输入历史 |
| `Ctrl+R` | 搜索持久输入历史 |
| `Ctrl+G` | 使用 `$VISUAL` / `$EDITOR` 编辑当前草稿 |
| 鼠标左键点击 | 展开 / 折叠思考行、工具活动组或重轮次总览行（支持 L1 → L2 两级钻取） |
| 鼠标拖拽 | 选择并复制 transcript 文本 |
| `@path` | 附加工作区文件；`Tab` 补全路径 |
| `!command` | 运行本地 shell 命令 |

## 会话与工作区

| 命令 | 说明 |
|---|---|
| `/status` | 工作区、git 分支、session、provider/model、mode、sandbox、trust、tools、usage 与缓存命中（有缓存 token 时）。 |
| `/context` | 按指令、工具定义、对话和工具结果估算下一轮输入 token 用量与窗口占比。 |
| `/session` | 当前 session 的 ID、标题、时间、消息数、usage。 |
| `/name <title>` | 重命名当前 session。 |
| `/new` | 新建 session；不删除旧 session。 |
| `/resume [id]` | 打开最近 session picker（优先显示自定义标题，占位标题则显示首条用户消息前缀，并附带目录、更新时间与完整 session ID），或直接恢复指定 ID；恢复后历史消息会重建到 TUI transcript。 |
| `/changes [id]` | 列出当前分支每个文件的最新快照，传完整 ID 查看编号代码块。 |
| `/changes reject <id> [编号…]` | 撤销快照中的选定代码块，省略编号撤销整个文件的这次改动。 |
| `/rewind [message-id]` | 选择/指定消息，恢复文件快照并把 branch 移到该消息；plan mode 下禁用。 |
| `/diff [staged\|path]` | 显示 git diff；使用 `--no-ext-diff --no-textconv --no-pager`。 |
| `/copy [last\|user\|tool\|selection\|code]` | 复制 transcript/选中文本/最近代码块到 OSC52 + 系统剪贴板。 |
| `/tools [+name\|-name\|reset]` | 列出/切换当前 session 的工具；关闭的工具不会出现在模型 schema，也会被 gate 拒绝。选择按会话持久化，重启和切换会话后恢复，fork 复制后独立调整；headless/ACP/HTTP/RPC 同样遵守会话禁用列表。 |
| `/model [provider] [model]` | 查看或切换当前模型；设置随会话保存。 |
| `/thinking [level]` | 设置当前模型的推理强度。 |
| `/mode <auto\|yolo>` | 切换审批模式；只读规划使用 `/plan`。 |
| `/init [apply\|cancel]` | 预览、写入或放弃工作区 `AGENTS.md` 的初始化建议（详见上文项目初始化）。 |
| `/trust [status\|allow\|deny]` | 查看/修改 workspace trust；信任后需重启加载项目配置/插件/MCP。 |
| `/login` | 打开模型 provider 登录向导（DeepSeek、OpenAI、Anthropic 或兼容端点）。 |
| `/logout [provider]` | 删除已保存的 provider 凭据；环境变量 key 不会被删除。 |
| `/clear` | 清空当前显示 transcript，不创建新 session。 |
| `/compact` | 压缩较早的上下文。 |
| `/fork [title]` | 从当前 branch 创建 fork。 |
| `/queue [prompt]` | 无参数打开队列 picker（revision、kind、文本/图片预览、入队时间与 ID），可编辑、撤回或清空；有参数时忙时作为 follow-up 入队、空闲时作为普通轮次发送。编辑使用 Enter 保存、Esc 取消并保留队列。 |
| `/transcript` | 打开冻结的只读 transcript 阅读态：PgUp/PgDn/↑/↓ 滚动，`[` / `]` 跳转用户消息，`/` 搜索并跳转，`c` 复制当前可见内容，Esc / q 退出；不影响后台流式事件。 |
| `/settings` | 集中查看与修改模型、推理强度、审批模式、思考显示、工具输出折叠、主题、输入历史开关 / 清空；显示作用范围与生效时间。`s` 保存，Esc 取消且不写入任何设置。 |
| `/paste [clear]` | 从剪贴板附加 PNG 图片，或清除草稿图片（详见[附件](#附件)）。 |
| `/expand [last\|all\|collapse]` | 展开或折叠最近 / 全部思考与工具输出。 |
| `/skills`、`/plugins`、`/mcp` | 列出已发现的技能、MoeJS 插件或 MCP 服务器。 |
| `/reload` | 重新加载技能、插件、MCP 与项目指令，并重建生成的系统提示。 |
| `/audit` | 查看最近的安全审计事件。 |
| `/doctor` | 查看 provider、沙箱、工具与 MCP 状态。 |
| `/help [group\|command]` | 浏览分组命令、快捷键与主题说明。 |
| `/quit`、`/exit` | 退出 TUI。 |

队列项由所有入口共用：会话型 follow-up 只在当前轮次成功结束时自动消费，轮次失败或取消后保留队列但不自动运行，可在 `/queue` 中编辑、撤回或清空。HTTP `queue_mode=enqueue` 接受的是持久化排队轮次，语义见 [Web API](web-api.md#排队重试与重连)。

## 输入历史、外部编辑器与阅读态

- **持久输入历史**：已接受的输入按 workspace 哈希保存在数据目录 `history/<sha256>.jsonl`（文件 0600、目录 0700，默认最多 10,000 条且 2 MiB）。历史可能包含敏感 prompt，按本地文件管理，不写入日志、审计或 trace；明显匹配凭据前缀的行会被跳过。可在 `/settings` 关闭历史写入或清空历史。
- **`Ctrl+R` 历史搜索**：增量反向搜索，保留当前草稿；`Ctrl+R` / ↑ 选择更旧匹配，↓ 选择较新匹配，Enter 填入输入框，Esc 恢复原草稿。`Ctrl+P` / `Ctrl+N` 与上下键行为不变。
- **`Ctrl+G` 外部编辑器**：使用 `$VISUAL`，否则 `$EDITOR`（支持带参数命令与引号）；将草稿写入数据目录下的临时文件并直接启动编辑器（不经过 shell）。返回后替换草稿；编辑器非零退出或失败时保留原草稿并清理临时文件。未配置时显示明确提示。
- **`/settings` 与用户偏好**：主题、工具输出折叠与历史开关写入数据目录 `ui.json`（0600，原子写）；模型、推理强度与审批模式复用现有会话设置。`MOTE_THEME` 环境变量存在时覆盖主题偏好并在面板中标明。

## 终端状态协议（OSC 7501）

TUI 支持 Program Status Protocol（OSC 7501，由 Rex 提出），向兼容终端上报 `idle`、`working`、`blocked`（`permission` / `question` / `auth`）、`done`、`error`。在直连 Rex 窗格（未设置 `TMUX`/`STY` 且 `REX_BLOCK` 以 `block:` 开头）中自动开启；其他终端可用 `MOTE_PROGRAM_STATUS=1 mote` 开启，`MOTE_PROGRAM_STATUS=0` 关闭。`-p`、`run`、`rpc`、`acp` 和 `serve` 不发送该记录；退出时保留最后的 `done`/`error` 记录。

## 任务清单与思考摘要

交互式 TUI 中 `update_plan` 默认可用（无需进入 `/plan` 或 `tool_search`）：模型会在输入框上方实时维护最多 12 步的任务清单（`●` 进行中、`○` 待办、`✓` 完成、`✗` 失败、`⊘` 跳过），显示 `N/M steps`、失败/跳过计数和当前活动焦点；全部进入终态后自动隐藏。超过 7 步时显示 `⋮ N earlier` / `⋮ N more` 窗口。

思考行折叠时显示耗时、随后的工具活动摘要和思考预览，例如 `✧ Thought for 4s, searched for 2 patterns, read 2 files, checked 1 web source · 1 failed · Let me inspect…`（展开时图标切换为实心 `✦`）；连续的同类型工具调用按语义分类合并为一行活动摘要（`✓ Explored 1 file, 1 search (main.go, main)`、`✓ Ran 2 commands (go test ./..., go build ./...)`、`✓ Edited 2 files (…)`、`✓ Fetched 2 pages (go.dev, …)`、`✓ Checked git (status, diff)`、`✓ Queried github 2 times (…)`），元工具（如 `tool_search`）静默吸收不打断分组；并行调用显示 `(done/total done)` 进度与墙钟耗时，运行中命令展示实时输出尾部与长耗时心跳，失败项保持在组内并以红色组头 + `⎿` 内联错误行呈现；多子代理并行调用以树形列表展示进度与状态。

已完成的复杂轮次（折叠过程行 `≥ 8` 行）会自动收起为一条紧凑总览行（例如 `✧ Worked for 1m 24s · 3 files edited, 4 commands, 8 explored`），展开后变为蓝色实心 `✦ Worked for …` 并列出中间所有思考与工具阶段（Level 1），再点击其中任一阶段行可进一步展开该阶段的完整输出或 diff（Level 2），再次点击总览行一键收起；轻轮次（`< 8` 行）不自动收起，可直接点击任意思考行或工具组展开详情。`Ctrl+O` 展开或折叠最近一处可展开的轮次总览、思考或工具活动组，展开内容以左侧竖线作为块级输出显示（包括 Markdown 代码高亮和 diff 底色）；`/expand all`、`/expand collapse` 批量切换。恢复历史会话时同样按消息重建思考摘要、工具分组和耗时。详细设计规范见 [tui-activity-spec.md](tui-activity-spec.md)。`/plan` 与 `update_plan` 的计划草稿流程保持不变。

## 计划、审查、任务、子代理

| 命令 | 说明 |
|---|---|
| `/plan` | 进入/显示 plan mode。 |
| `/plan <task>` | 以只读方式生成计划，模型会调用 `update_plan`。 |
| `/plan approve` | 恢复原权限模式，并启动执行计划的普通 turn（仍走审批）。 |
| `/plan off` | 退出 plan mode，恢复原权限模式。 |
| `/goal [--verify "<cmd>"] [--cycles N] [--budget USD] <目标>` | 启动长程多轮自主目标模式：支持自动验收门、Goal Ledger 抗压缩漂移、无进展熔断与预算上限（详细规范见 [goal-and-recovery-spec.md](goal-and-recovery-spec.md)）。 |
| `/goal status` / `/goal stop` | 查看当前会话目标进度/里程碑/验证状态，或中止活跃目标循环。 |
| `/review [staged\|path]` | 生成 diff 并启动只读 review turn；不修改文件。 |
| `/tasks [list\|log <id> [page]\|stop <id>\|run <cmd>]` | 管理当前 session 的 background shell jobs；`run` 先走 policy（deny/ask/allow），需要审批时会弹确认。 |
| `/tasks tty <命令>` | 启动 Unix 交互终端。 |
| `/tasks send <id> <内容>`、`/tasks eof <id>` | 向本会话进程发送一行或 EOF。 |
| `/agents diff <id>` | 查看空闲子代理的独立改动。 |
| `/agents merge <id>`、`/agents discard <id>` | 确认合并或放弃子代理改动。默认选项为取消。 |
| `/agents` 或 `/agents list` | 打开子代理选择器或列出完整 ID 与待答问题。只显示当前会话直接委派的代理，排除 fork。 |
| `/agents report <id>` | 立即查看状态、待答问题或最新完成的报告。 |
| `/agents wait <id> [秒]` | 异步等待报告或问题，默认 30 秒，范围 0–120 秒。超时不会停止代理。 |
| `/agents answer <id> <问题ID> <回答>` | 回答指定问题。过期或已回答的 ID 不能再次使用。 |
| `/agents send <id> <任务>` | 在空闲子会话中开始新的后台轮次。 |
| `/agents steer <id> <指令>` | 纠正运行中的代理，在下一步边界注入指令。 |
| `/agents stop <id>` | 请求停止正在运行或等待回答的代理。 |
| `/search <query>` | 搜索当前 active branch；结果用 picker 展示。 |
| `/export [path]` | 导出当前 branch 为 `.md`、`.jsonl` 或 `.html`；默认 `mote-session-<id8>.md`。 |

## 本地修改与回退

等当前操作结束后再运行 `/changes`。每次用户请求是一个可选的回退点。内置文件工具在落盘前保存修改意图和原始内容。模型可以通过 tool_search 加载 apply_patch，提交带行号的统一文本补丁。使用 `--- a/path` 和 `+++ b/path`，新建或删除的一侧用 `/dev/null`。上下文与原文必须准确匹配。单批最多 128 个文件，原文合计最多 64 MiB，补丁和单文件各限 8 MiB。重命名请用 move_file。

修改默认保留。例如先执行 `/changes`，再用 `/changes <id>` 看改动。输入 `/changes reject <id> 2 4` 撤销第 2 和第 4 块，保留其余内容。操作会创建新快照，旧编号随之失效。创建、删除和大文件只支持按文件撤销。用 `/rewind` 选择用户消息可回退多轮。Shell 和外部工具的副作用不在快照内。

补丁、合并和回退先预检整批内容，逐文件替换。若执行失败，逆序恢复已写文件。外部并发修改会阻止覆盖和回滚，应根据错误检查相关文件。中途崩溃可能留下部分改动和待核对的快照。其他进程仍可看到中间状态。

## 交互终端

前台 run_command 和 `!命令` 显示实时输出。每个通道最多推送 64 KiB，完成后显示有界结果。模型可用 background=true 加 interactive=true 启用输入管道，或在 Unix 上设 tty=true。write_stdin 原样发送，提交命令时应包含换行。请勿通过工具发送密码。PTY 合并两路输出并使用固定的 120×32 窗口。

1. 输入 `/tasks tty sh -i`，通过审批后用 `/tasks list` 查看完整 ID。TUI 交互终端超时为 1 小时。
2. 输入 `/tasks send <id> cd src`，再输入 `/tasks send <id> pwd`。两次命令运行在同一进程中。
3. 用 `/tasks log <id>` 看最新输出，用 `/tasks log <id> 1` 查看第一页，每页 16 KiB。只保留最新 256 KiB，窗口会随输出滚动。模型可用 bash_output 的 offset 和 limit。
4. 用 `/tasks eof <id>` 发送 EOF，或用 `/tasks stop <id>` 终止任务。取消按进程组处理，自行创建新会话的外部进程可能逃离原组。

## 后台代理协作

可写后台任务在 Git 根目录使用独立工作树，从已提交的 HEAD 开始。先用 `/agents diff <id>` 审查，确认后用 `/agents merge <id>` 合并或 `/agents discard <id>` 放弃。工作区根目录没有 `.git` 时默认降为只读。冲突处理和退出后找回未合并文件见[子代理与工作树](agents.md)。

例如，父代理委派了一次目录审查。输入 `/agents list` 找到子代理 ID，再用 `/agents wait <id>`。当子代理调用 `ask_parent` 时，状态变为 `waiting`，界面显示问题和带有两个 ID 的答复命令。将末尾的 `<answer>` 换为实际答案，提交后再次等待。报告完成后，可用 `/agents send <id> 追加检查测试覆盖率` 延续原会话。父轮次忙时也能查看和回答问题，发送新任务需等父轮次结束。

模型通过 `spawn_agent` 默认同步委派。指定 `background=true` 会返回子会话 ID。模型可以调用 `list_agents`、`wait_agent`、`answer_agent`、`send_agent` 和 `cancel_agent`。模型的等待参数 `timeout_ms` 使用毫秒，默认 30000，范围 0–120000。0 表示立即查询。模型答复和取消按写操作审批。后台代理不能使用父轮次的用户交互回调，需要用户审批的操作会被拒绝。

后台费用记录在子会话，同一根轮次共享费用上限和并发名额。删除空闲父会话会取消并等待后台后代，关闭关联浏览器和 shell，保留子会话历史和独立 fork。退出 Mote 会取消并等待后台代理。`-p`、`run` 和 `exec` 单次调用只支持同步委派。

正常完成显示 `completed`，失败显示 `failed`，取消显示 `cancelled`，没有终态记录时显示 `interrupted`。费用或步数耗尽时显示 `cost_limit` 或 `max_turns`。重启后可读取 SQLite 已保存的最终报告，并恢复普通后台代理的原始工具、只读和审批限制；待答问题仍只在进程内有效。独立工作树代理的临时目录和私有工具目录不跨重启恢复，重启后需重新委派。

## 附件

### `@file`

- `@README.md`、`@src/main.go`、`@"docs/a b.md"`。
- 只接受 workspace 内相对路径；拒绝绝对路径、`~`、Windows drive/UNC、`..`、NUL/CR/LF 等换行控制字符。
- 单文件最多 64 KiB，总计 256 KiB，最多 20 个。
- 二进制、目录、策略拒绝（deny/ask）或不存在文件会跳过，并在 attachment 块中提示。
- 文件内容用 `<untrusted-data>` 包裹；`Message.Metadata` 保留 `original_prompt` 和 `mentions`。
- Tab 补全 workspace 路径；带空格的路径会插入 `@"..."`。

### 图片

- macOS/Linux：`Ctrl+V` 或 `/paste` 读剪贴板 PNG。
- Windows：`Alt+V` 或 `/paste`；`Ctrl+V` 保留文本粘贴。
- `/paste clear` 清除草稿图片。
- 只接受 PNG，最大 10 MiB；附件行显示数量/文件名，不渲染 base64。
- 图片随 `TurnInput.Images` 发送给支持视觉的 provider。

## 导出与隐私

`/export` 只在 workspace 内写文件，权限 0600，最大 8 MiB。导出内容是原始 session 数据，可能包含敏感信息；不会自动上传，也不会嵌入图片 base64。

## Windows/CMD

- 启动时保存并设置 console code page 65001，退出时恢复。
- 推荐 Windows Terminal；CMD 下使用 `mote --version`、`mote doctor` 等 smoke 检查。
- 原生 CMD 控制台没有 bracketed paste。多行粘贴时，紧随文本输入的 Enter 会按剪贴板内容前缀核对；匹配时作为换行插入而不是提交，CRLF 带来的额外 LF 也会被忽略。Windows Terminal 等支持 bracketed paste 的终端直接走粘贴事件。该检测依赖系统剪贴板可读。
- `Ctrl+C`（包括以控制台信号形式到达的取消）统一按取消键处理：中断当前轮次或操作、清空草稿，再次按下退出；不会跳过终端恢复直接结束进程。
- 明确不提供原生 OS 沙箱（非目标，不做也不排期）；命令默认按应用层策略与审批运行，`doctor` 会报告 `backend=none`。`no_network=true` 因无法强制隔离而被拒绝。需要 OS 级隔离时请在 WSL2 或容器中运行。
- CI 运行 `scripts/test-windows.ps1`，覆盖 `--help`、`run --help`、`doctor --json`、`cmd.exe` 启动和 `--prompt` 拒绝路径；Go 回归覆盖多行粘贴检测、CRLF 处理和 Ctrl+C 取消。
