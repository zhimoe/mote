# 配置、信任与沙箱

## 工作区和配置来源

默认使用当前目录。可用 `--workspace` 选择根目录。全局配置默认位于 `~/.config/mote/config.json`，可用 `MOTE_CONFIG_DIR` 更换目录。参照 [配置样例](../config.example.json) 填写需要覆盖的字段。配置中的 `workspace` 留空或填 `.`，与选定根目录冲突或使用未知字段会导致启动失败。

运行 `mote login` 或 TUI `/login` 选择 DeepSeek、OpenAI、Anthropic 或 OpenAI 兼容端点；也可直接在配置中配置 provider。通过 `mote doctor` 检查配置。登录凭据按 0600 权限原子写入。`/logout` 只删除已保存的凭据，环境变量仍然生效。

用 `/trust status` 查看信任状态。先检查项目内的 `.mote/config.json`、插件、MCP、技能和指令，再用 `/trust allow` 授权并重启。项目指令可来自 `MOTE.md`、`AGENTS.md`、`AGENTS.override.md` 或 `CLAUDE.md`。用 `load_skill` 加载技能，`read_skill_resource` 读取技能目录内最多 128 KiB 的 UTF-8 资源。

## 工具权限

审批模式只有 `auto` 和 `yolo` 两种，默认 `auto`；规则优先级为 deny、ask、allow。`auto-edit`、`read-only`、`full-auto` 等旧名会被拒绝。

- `auto`：自动放行读、工作区内写入、系统临时目录新建文件，以及普通 Shell 命令（包括 `&&`、管道、`cd`、`sed`、解释器脚本等）。写入工作区外已有路径、破坏性命令（如 `git reset --hard`、`git clean -fd`、`git push --force`、`git checkout -- .`）、敏感文件（凭据、`.env`、agent 配置等）、访问凭据的命令和显式 ask 规则仍要求审批；`.git` 元数据写入属于硬拒绝边界（见下）。
- `yolo`：跳过常规文件和命令审批（包括复合命令、破坏性命令提示与消费不可信输出后的常规工具调用）。显式 deny/ask 规则、protected path、危险命令黑名单、`.git` 元数据硬拒绝、敏感文件与凭据访问命令、`browser eval/download` 仍要求审批或拒绝。
- `plan`：只读边界，由 `/plan`、`/review` 进入，禁止写入和执行；退出时恢复到进入前的 `auto` 或 `yolo`。

Git 元数据是硬边界：直接写工具（write/edit/patch/move 等）指向 `.git` 目录或工作树 `.git` 指针文件时在所有模式（含 `yolo`/`plan`）直接拒绝；Shell 写入（重定向、`tee`、`cp`/`mv`/`rm`/`mkdir`/`chmod`、`sed -i`、`perl -pi`、解释器写入、修改配置的 `git config`、以及 `sh -c` 等嵌套命令）同样直接拒绝且不进入审批。读取 `.git/config`、`git status`、`git config --list` 等只读操作仍允许。OS 沙箱在 `workspace-write` 下同时把 `.git/config`、`.git/config.worktree`、`.git/hooks` 与工作树 `.git` 指针文件设为只读、`~/.gitconfig` 与 `~/.config/git` 设为禁止写入，作为策略层之外的纵深防护。

规则支持 `tool`、`*` 或 `tool(pattern)`：命令按完整命令做 glob（`*`/`**`/`?`）匹配，文件按路径 glob 匹配绝对路径或工作区相对路径，`shell(...)` 和 `run_command(...)` 同样适用于 `write_stdin` 输入。敏感操作（写 `.env`/凭据、访问凭据的命令）在包括 `yolo` 在内的所有模式下都需要审批，且不会被会话内持续授权绕过。会话中的持续授权只匹配相同工具和参数。`git_commit` 默认提交已有暂存区，传 `paths` 时仅暂存并提交指定路径。

`web.allowed_domains` 与 `web.denied_domains` 限制外部 HTTP 出口。规则为精确小写主机名或通配子域（如 `*.example.com`，同时匹配根域），deny 优先；配置非空 allow 时仅允许匹配主机。`web_fetch` 在发起请求、DNS 解析前的拨号和每次重定向时校验，并拒绝带 URL 凭据的地址；`web_search` 通过同一拨号策略限制搜索服务主机。`browser` 在 `open` 前校验初始 URL 并拒绝内嵌凭据；配置 allow 时还向 agent-browser 传入 `--allowed-domains` 拦截导航、子资源、WebSocket 和 `sendBeacon`。仅配置 deny 时 Mote 只校验直接 `open` 的 URL，页面内导航、重定向和子资源请求需依赖外部出口隔离或改用 allowlist。

工具输出被标记为不可信（网页抓取/搜索、浏览器、MCP、插件、codemode 等）并进入当前轮次后，在 `auto` 模式下后续访问外部能力（`web_fetch` 新来源 origin、`browser` 变更动作、变更型或未显式声明只读免确认的 MCP/插件工具）以及具备网络出口或访问敏感/环境变量的 Shell 命令（如 `curl`、`wget`、`ssh`、`git push`、`python -m http`、`printenv` 等）会重新要求审批；同轮或同会话已放行来源（origin，如 `https://hacker-news.firebaseio.com`）下的后续 `web_fetch` 不重复弹窗，但跨到新来源仍需审批；`browser` 的只读观察动作（如 `snapshot`、`get_text`、`diff`、`tabs`、`console`、`network`、`screenshot`）不触发污点重审弹窗，会话持续授权按 `browser` 动作粒度隔离；`web_search` 仅请求用户配置的固定搜索引擎，不触发污点重审弹窗，但其结果仍包裹为不可信内容并标记当前轮次污点；沙箱内的纯本地校验命令（如 `go test`、`pytest`、`npm test`）或已启用 `sandbox.no_network=true` 的非敏感本地命令不会额外阻塞；`yolo` 模式作为显式配置的自主执行模式不追加污点重审（保护路径、危险命令和敏感凭据守卫仍然生效）。显式标注 `ReadOnlyHint=true` 且配置 `require_confirmation: false` 的只读 MCP 工具按其配置不追加 taint 审批，但输出仍包裹为不可信内容并转义内部 `</untrusted-data` 闭合标签。用户/配置目录和受信任工作区的技能文件与项目指令同级信任，`read_skill_resource` 读取不标记污点，但读取后再执行脚本仍受 shell 策略与沙箱约束。本地只读工具仍可继续使用，已按原工具和参数授权过的调用不重复询问。

## 远程 MCP OAuth

远程 MCP（`transport` 为 `http`、`streamable-http` 或 `sse`）可在配置中启用 OAuth 2.1：

```json
{
  "mcp_servers": {
    "remote": {
      "enabled": true,
      "transport": "http",
      "url": "https://mcp.example.com/mcp",
      "oauth": {"enabled": true, "scopes": ["mcp:tools"]}
    }
  }
}
```

先运行 `mote mcp login [--workspace DIR] remote`，Mote 会打印授权地址并尝试打开本机浏览器，授权结果回到本机回环回调端口。凭据按工作区哈希保存在数据目录的 `mcp-oauth/` 下，令牌、客户端密钥文件权限为 0600，目录为 0700。`mote mcp logout remote` 先调用撤销端点（若授权服务器提供），再删除本地凭据；`mote mcp status` 或 `mote mcp` 显示 `oauth=true` 和 `auth=required`（JSON 状态字段为 `auth_required`）。需要 OS 级隔离或不同租户时不要共享同一个数据目录。

客户端通过 RFC 9728 受保护资源元数据（含 `WWW-Authenticate` 中的 `resource_metadata` 回退）和 RFC 8414/OIDC 授权服务器元数据发现端点，校验发送者与授权服务器、资源 URI 一致，要求 PKCE S256；未配置 `client_id` 时使用动态客户端注册（RFC 7591），也支持 `client_secret_basic`/`client_secret_post`。授权码换取和刷新请求携带 `resource`，绑定到该 MCP 服务器 URL。访问令牌过期前 30 秒或收到 401 时自动用刷新令牌续期并重试一次（请求体不可重放时要求显式重试）；无刷新令牌或刷新被拒时删除凭据，JSON 状态标记 `auth_required=true`，CLI 显示 `auth=required`。可配置 `oauth.client_id`、`oauth.client_secret`、`oauth.scopes`、`oauth.redirect_url`（仅回环 HTTP）和 `oauth.authorization_server` 覆盖发现结果。凭据与 MCP 配置中的静态 Header 同属敏感数据；不要提交到版本库。

## 数据留存

SQLite 会话按工作区绝对路径查询。无法确定归属的旧审计记录保留在数据库中，工作区查询不显示。使用 `mote audit` 或 `GET /api/v1/audit` 查询审计记录。

事件文本、追踪参数、审计详情和溢出到磁盘的工具输出会尽力脱敏。文本流和思考流分别缓冲可能的凭据片段。待判定的凭据超过 16 KiB 时，该次模型响应的对应通道停止输出。原始会话历史、上传和发布的文件仍可能包含敏感数据。将密钥、配置和数据库放在工作区外。

TUI 输入历史保存在数据目录 `history/<workspace-sha256>.jsonl`（0600，目录 0700，默认最多 10,000 条且 2 MiB），只记录已接受提交的输入并跳过明显凭据前缀，但可能包含其他敏感 prompt；可在 `/settings` 关闭或清空。TUI 用户偏好（主题、工具输出展开、历史开关）保存在数据目录 `ui.json`（0600）。外部编辑器临时草稿写入数据目录 `tmp/`（0600）并在结束后删除。跨会话个人记忆保存在配置目录 `memories.json`（默认 `~/.config/mote/memories.json`，0600，单条上限 500 字符），自动拒绝写入疑似密钥、令牌或密码的文本。上下文裁剪记录保存在 SQLite `context_replacements`，fork 时按新消息 ID 复制；原始工具输出消息与溢出文件保持不变。

## 部署边界

- 一个服务实例对应一个受信任工作区；所有会话共享工作目录、SQLite 和默认配置。审批模式、模型、推理强度、禁用工具、计划草稿和子代理授权范围按会话持久化，互不串用。凭据缺失时历史会话仍可打开，新轮次返回明确的缺少密钥错误。
- SQLite 保存近期事件、排队工作、插话、消息、trace 与终态。审批、提问的回复通道只在原轮次存活期间有效。
- 单个静态 Bearer Token，持有者可访问该实例全部会话和模式设置；`mote serve` 本身没有租户、RBAC 或按工作区的资源归属。需要这些能力时在前面部署独立[多租户网关](gateway.md)：网关维护用户/角色/归属/配额与对象存储，每个工作区一个独立 worker 和令牌，浏览器不接触 worker 令牌。
- 浏览器、MCP 和 shell 仍是外部进程；沙箱是否生效取决于平台后端和配置。

## 运行参数

- `sandbox.mode` 默认为 `workspace-write`，`require` 默认为 true。Shell、Git、浏览器和 stdio MCP 共用执行层。macOS 和 Linux 在 `require=true` 且后端不可用时拒绝受保护命令，`require=false` 才允许告警降级；`no_network=true` 时必须有后端。Windows 不提供原生 OS 沙箱，且明确不计划实现（非目标）：原生 Windows 上命令按应用层策略与审批运行，`doctor` 和 `capabilities` 上报 `backend=none`，`no_network=true` 因无法强制隔离而拒绝。需要 OS 级隔离时使用 WSL2 或容器。
- Linux 需要 bwrap 和 prlimit。运行环境仅挂载系统运行目录、工作区和显式写目录，隔离 PID 与 IPC。单进程限制为 600 秒 CPU、512 MiB 文件、1024 个文件描述符。部署者另行设置容器内存和进程总量。
- `web.browser_egress_isolated` 是部署者对外部网络隔离的声明。启用前应在浏览器所在网络阻断私网、回环和元数据访问，覆盖 DNS、重定向和页面脚本。`permissions.allow_private_net` 默认为 `false`（在 `web_fetch`、`web_search` 与 `browser open` 中默认拦截回环、RFC1918 私网和 `169.254.169.254` 元数据地址），同时 `browser` 连接自身托管的本机 Chrome CDP 调试端口无需开启该项；需要访问私网或本机开发服务时再显式设为 `true`。截图与下载仅创建工作区内尚不存在的新文件。
- profiles 中可用 `requires_api_key: false` 和显式 base_url 配置免密 OpenAI 兼容端点。Anthropic 的 `thinking_budget` 为零时不开启手动思考，启用时最少 1024 且小于 max_tokens。o 系列可设置 `reasoning_effort`。
- `prices_per_million` 可覆盖 input、output、cache_read、cache_write 四项美元单价，配置时请完整填写。未配置的未知模型按 15、75、15、18.75 估算。内置估算沿用 c075e8b 价格表，不代表最新报价。
- 子任务 front matter 可指定同一提供方的 `model`、`allowed_tools` 和 `max_turns`。省略白名单时继承父级，空数组禁用全部工具。默认 15 步，max_subagent_depth=0 禁用委派。
- 后台委派继承有效模式、只读限制、工具交集和模型选择。可写后台任务从 Git 根目录的 HEAD 创建独立工作树，工作区根目录没有 `.git` 时默认降为只读。后台任务与父会话共享根轮次预算，分开记录用量，不能使用父轮次的审批或问答回调。Runtime 关闭时取消并等待后台代理退出。删除空闲父会话会递归取消并等待后台后代，关闭对应的浏览器与 shell。子会话历史和独立 fork 保留。若有单独恢复且正在使用的子会话，删除可能返回 busy。
- `agent.max_parallel_agents` 为每个根轮次的活跃子代理上限，默认和零值均为 4。同步、后台和嵌套代理都占用名额，达到上限时立即返回工具错误。独立根轮次互不占用。
- `agent.max_cost_usd` 为零时不限制费用。正值时，同一任务树一次只允许一个模型请求（含自动压缩），按返回的用量估算扣费后放行下一次。单次请求可能超额。同步用量已计入父 trace，后台用量查各自的 trace。汇总时不要重复累加同步子任务。

- DeepSeek 内置 profile 默认 `max_tokens=65536`（此前为 32768/8192），其他内置 profile 默认 `32768`，避免 high 思考级别下推理内容耗尽输出预算而提前结束；需要更长回复时可在 profile 中继续调大。
- 循环恢复与压缩：`agent.max_output_continuations`（默认 2，0 关闭）控制输出被 `length` / `max_tokens` 截断后的续写次数；`agent.max_output_tokens_boost`（默认 `8192`，0 关闭）在首次截断时尝试提升本轮 `max_tokens`。工具参数因输出截断导致 JSON 解析失败时，引擎自动触发 `truncated_tool_args_retry` 注入拆分写入引导并重试一次。模型返回上下文溢出（413 / `context_length_exceeded`）时按三级渐进阶梯恢复：先就地激进裁剪最旧大工具输出（`overflow_prune_retry`），仍溢出再执行结构化自动压缩（`overflow_compact_retry`），压缩输入本身仍超限时按折半字符预算重试压缩（`overflow_compact_halved_retry`）。同一工具错误重复 3 次或同一文件连续修改超过 3 次而无验证通过时，引擎触发 `semantic_loop_nudge` 提醒切换策略。压缩使用结构化摘要模板，`agent.compact_max_tokens`（默认 2048）、`agent.compact_input_chars`（默认 48000）与 `agent.compact_max_failures`（默认 3）分别控制摘要输出预算、输入字符预算和连续失败熔断；摘要失败不会写入本地截断回退，达到阈值返回明确错误。每次恢复 / 重试写入 trace 的 `transitions`，`done` 事件同时携带。详见 [goal-and-recovery-spec.md](goal-and-recovery-spec.md)。
- 文件状态与工具结果缓存：引擎按会话维护 `FileStateCache`，对已有文件的 `edit_file` / `write_file` / `apply_patch` 强制先读后改并检测外部并发修改；回退与审查写入同步更新缓存。`agent.max_tool_output_bytes`（默认 30720）控制单次工具输出内联上限（超出落盘并返回头尾预览）；`agent.tool_result_budget_tokens`（默认 0，自动取 `compact_threshold` 一半）在组装模型请求前把最旧的只读 / 搜索 / shell 结果替换为带消息 ID 与 `spill_path` 的占位符，替换记录随分支持久化。System 提示拆为稳定前缀与动态块：稳定前缀包含身份与工作风格、由活动工具元数据生成的 `<tools>`（`PromptSnippet`）与 `<tool_rules>`（`PromptGuidelines` 去重），可选 `agent.system_prompt_file` 追加内容，以及托管运行环境或检测到 `rg` / `fd` 时生成的 `<runtime_environment>`；动态块包含受信任时的 `<project_instructions>`、按重要度排序的 `<personal_memory>`（最多 30 条 / 4 KiB，由 deferred 工具 `memory` 显式维护；另提供 `search_sessions` 检索本工作区历史会话）与 `<skills>`（`<available_skills>` XML 目录、使用策略、转义、确定性排序与 16 KiB 预算，超出条目以注释说明省略）。仅当活动注册表包含 `tool_search` 时生成检索说明；`tool_search` 的激活按会话保持，自定义工具过滤始终限制实际下发的 Schema。提示词在工具、插件与 MCP 注册完成后构建，并在重载、技能刷新（包括 `GET /api/v1/skills`）、指令更新或运行环境启动后重建。内置工具稳定排序在前，插件 / MCP 与按需激活的 deferred 工具稳定排序在后；Anthropic 在稳定前缀末尾放置块级缓存断点，其他 Provider 依赖确定性序列化。`/status` 与 `/context` 在有缓存 token 时显示缓存命中率。
- 沙箱子进程环境白名单保留 `GOPATH`/`GOCACHE`/`GOMODCACHE`/`GOROOT`/`GOTMPDIR` 以及 `RUSTUP_HOME`/`CARGO_HOME`/`RUSTUP_TOOLCHAIN`，便于 Go/Rust 工具链在 workspace-write 下工作。临时文件应写入工作区内，系统 `/tmp` 在 macOS 沙箱下不可写。
- 共享运行环境：`serve`、TUI 与 headless（`-p` / `run` / `exec`）启动时会在后台准备 `<data_dir>/runtime`（`MOTE_DATA_DIR` 或默认数据目录；`MOTE_RUNTIME_ENV_DIR` 可指定已有目录）；`rpc` 与 `acp` 不主动启动准备，仅使用已有环境。Python 环境优先用 `uv venv`（没有 `uv` 时用 `python3 -m venv`）创建在 `runtime/python`，并安装 `pypdf`、`pdfplumber`、`python-docx`、`openpyxl`、`python-pptx`、`reportlab`、`Pillow`、`requests`、`httpx`、`pandas`、`numpy`、`matplotlib`。安装完成后以及缓存命中时都会用 `-I` 隔离解释器与 `importlib.util.find_spec` 校验全部依赖（`python-docx` / `python-pptx` / `Pillow` 对应导入名 `docx` / `pptx` / `PIL`），失败会通过 `Manager.Err()` 或 `Provision` 返回，损坏的共享环境不会被自动清空。Node 仅在宿主同时存在 `node` 与 `npm` 时把 `docx`、`pptxgenjs`、`xlsx` 安装到 `runtime/node` 并通过 `NODE_PATH` 暴露；缓存命中还要求各包清单存在，否则重新安装，缺少工具链时保持可选且不标记就绪。准备过程使用进程锁与 30 分钟失败退避，并向 Shell 子进程注入 `PATH`（Python、Node 与 `MOTE_TOOLS_DIR` 优先）、`NODE_PATH`、`MOTE_RUNTIME_ENV`、`MOTE_PYTHON`、`VIRTUAL_ENV`、`PYTHONDONTWRITEBYTECODE=1` 及 `runtime/cache` 下的 `MPLCONFIGDIR` / `XDG_CACHE_HOME` / `PIP_CACHE_DIR` / `UV_CACHE_DIR` / `NPM_CONFIG_CACHE`。沙箱只读挂载环境目录、仅可写 `runtime/cache`（缓存与 `.pyc` 禁写），Linux bwrap 会额外只读绑定该目录；云端镜像可预热该目录或挂载持久化卷。`MOTE_DISABLE_RUNTIME_ENV=1` 可关闭自动准备。Bash 无虚拟环境概念，直接使用系统 shell 与注入后的 `PATH`；Windows 原生命令在 `cmd.exe` 中执行。
- 内置技能：`internal/skills/builtin` 内嵌 `pdf`、`docx`、`xlsx`、`pptx` 四个技能（含只读解析脚本 `extract_pdf.py`、`read_docx.py`、`read_xlsx.py`、`read_pptx.py`），启动时原子物化到 `<data_dir>/builtin-skills/<version>` 并带 `.ready` 标记。发现顺序为内置技能、`~/.config/mote/skills`、`~/.agents/skills`、受信任工作区的 `.agents/skills` 与 `.mote/skills`、`skills_dirs` 配置目录，后出现的同名技能覆盖先前的，因此用户、工作区或配置目录可覆盖内置技能；可在 `config.json` 通过 `disabled_skills` 按名称禁用特定技能（含内置技能）。`<skills>` 提示区段以 `<available_skills>` XML 列出名称与压缩后的描述，包含使用策略、转义与 16 KiB 字节预算；`load_skill` 返回技能目录路径，`read_skill_resource` 读取目录内资源，技能脚本可直接运行。`read_image` 为 deferred 工具，可把工作区图片附加给支持视觉的模型。

## 环境变量

除配置字段外，以下环境变量影响启动与运行行为：

| 变量 | 说明 |
|---|---|
| `MOTE_CONFIG_DIR` | 配置目录，默认 `~/.config/mote`（`config.json`、`credentials.json`、用户技能与插件）。 |
| `MOTE_DATA_DIR` | 数据目录（SQLite、上传与产物、`builtin-skills/`、`runtime/`、输入历史与 `ui.json`）。 |
| `MOTE_RUNTIME_ENV_DIR` | 共享运行环境根目录，默认 `<data_dir>/runtime`。 |
| `MOTE_DISABLE_RUNTIME_ENV` | 非空时关闭托管运行环境的自动准备，仍可使用已有环境。 |
| `MOTE_TOOLS_DIR` | 附加工具目录（如随应用分发的 `rg`、`fd`、`agent-browser`）：优先解析、注入 `PATH`、写入系统提示检索说明并在沙箱中只读挂载。 |
| `MOTE_THEME` | 覆盖 TUI 主题偏好，并在 `/settings` 中标注。 |
| `MOTE_PROGRAM_STATUS` | `1` 强制开启、`0` 关闭终端 OSC 7501 状态上报；直连 Rex 窗格自动开启。 |
| `MOTE_SERVE_TOKEN` | `mote serve` 的固定 Bearer 令牌。 |
| `MOTE_NO_NATIVE_CLIPBOARD` | 非空时禁用原生剪贴板调用（适用于 SSH 等远程环境）。 |
| `MOTE_GATEWAY_SIGNING_KEY` | `mote-gateway` 的签名密钥，未设置时每次启动随机生成。 |
| `MOTE_REQUIRE_NATIVE` | `go test ./internal/sandbox` 时要求原生 OS 沙箱实际可用。 |

`MOTE_RUNTIME_ENV`、`MOTE_PYTHON` 等由 Mote 注入给 Shell 子进程，用于指向托管环境，不作为启动配置。

## 执行环境与验收

**默认策略**　保留 workspace-write 和 require=true。工作区写权限适用于受保护的子进程，不保证任意文件读取受限。macOS 已取消对系统临时目录的通用写入授权。需要临时文件的工具应使用工作区内专用目录。doctor 会尝试通过已启用的后端启动短命令。容器中即使安装了 bwrap，内核仍可能拒绝创建命名空间，应在目标环境复跑下列检查。

~~~sh
mote doctor
MOTE_REQUIRE_NATIVE=1 go test -count=1 -v ./internal/sandbox
~~~

**Windows**　明确不做原生文件和网络隔离（非目标，不排入路线图）。原生 Windows 上 `sandbox` 后端为 `none`，Shell、Git、浏览器 CLI 和 stdio MCP 按应用层策略与审批运行，不提供 OS 级约束；`doctor` 和 `capabilities` 明确上报 `backend=none`、`available=false`。`no_network=true` 因无法强制隔离而拒绝。Job Object 进程清理只终止子进程，不等同于文件或网络隔离。需要 OS 级隔离时，在 WSL2（复用 Linux `bwrap`）或容器中运行，并把工作目录和凭据保留在该环境内。Windows CI 检查缺失后端时的降级/拒绝行为和进程清理基础回归。

**Worker**　同一工作区的审批、取消和连接由当前服务持有，继续使用进程内 Worker。SQLite 模式下，serve 在数据库旁按工作区路径取得排他文件锁，再启动队列恢复。重复进程退出，进程结束后系统释放锁，无须删除锁文件。仅支持本地文件系统，不提供分布式协调。不同信任域分别使用独立虚拟机或容器、系统身份、工作区、配置与数据目录、凭据、令牌及网络策略。禁止把同一实例的不同会话分给互不信任的用户。

**浏览器**　在 macOS 安装 Chrome 并将 agent-browser 0.45.x 加入 PATH 后，从仓库根目录运行 [scripts/test-chrome.sh](../scripts/test-chrome.sh)。脚本使用临时 Chrome 配置和随机本机调试端口，测试使用短路径 HOME，避免 Unix 套接字长度超限。Seatbelt 内的客户端通过 CDP 验证本地跳转、文本、截图和关闭。测试显式允许回环访问。生产环境应将浏览器单独隔离并限制调试端口，另验收出口、下载和异常退出回收。

持久模式下，同一 Profile 使用一个 agent-browser 守护进程启动 Chrome。每个 Runtime、对话、`session` 标签组合有独立的 CDP 客户端和固定的标签页。跨工作区共用 Cookie 和站点存储，需要隔离账号时请设置不同的绝对路径 `web.browser_profile_dir`。关闭任务会释放自己的标签页。有头浏览器保留供后续使用，无头浏览器在最后一个任务退出后关闭。禁用持久化时使用独立浏览器，显式 CDP 或自动连接模式不管理外部浏览器进程。

`mote browser status` 查看路径，`login [URL]` 打开独立登录页，`preview [目标ID]` 列出页面或读取单帧，`stop` 关闭空闲实例。`clear PROFILE_PATH` 会删除指定的整个托管目录与恢复文件，仅可用于确认过的当前配置路径。使用中的 Profile 会拒绝停止和清理。

`web.browser_max_sessions` 默认 8，0 表示不限。上限按 agent-browser 的 socket 目录计算，托管 Chrome 自身也占一个名额。达到上限时，先查看本对话的 tabs 并释放已完成的任务页。

建议对交互和等待使用 `observe="auto"`。0.45.1 会返回快照或增量、请求稳定状态和失败摘要。旧版退回只读快照。历史导航的 refsValid 为真时可复用引用。过期引用只触发重新观察，不自动重复提交。

仅在制作 SOP 并获批准时，在新 session 标签的 open 上设置 `capture=true`。录制期间不要输入凭据。调用 `flow_steps` 获取脱敏步骤草稿，close 后停止录制。定时执行使用经核对的 SOP 和重新定位的控件，遇到人工确认即停止。

工具调用示例
- `{"action":"open","url":"https://example.org","session":"report","observe":"auto"}` 打开并观察。后续操作须沿用标签，`tabs` 列出当前对话的标签。
- `{"action":"act","session":"report","steps":[{"action":"fill","ref":"@e1","value":"hello"},{"action":"click","ref":"@e2"}],"observe":"auto"}` 按序执行至多八步，逐步检查权限及网址，点击只能在最后。失败时已完成的操作不会回滚。高风险步骤设置 `confirm` 和 `reason`。
- `wait` 的 `condition` 可为 text、url、selector、load、ms。`diff` 查看快照变化。`frame` 用 ref 选择 iframe 或 main。用 `console` 和 `network` 检查日志与请求摘要。`upload` 使用 ref 和工作区根目录文件名 value，需要交互确认，上限 8 MiB。

设置 `web.allowed_domains` 时向 agent-browser 传入 `--allowed-domains`，由其拦截导航、子资源、WebSocket 和 `sendBeacon`；仅设置 deny 时 Mote 只校验 `open` 的直接 URL。`browser` 的 `screenshot` 只创建尚不存在的 `.png`；`download` 需要 `ref`，`value` 省略时使用 `download-<uuid>`，目标为根目录下不存在的新文件，写入使用 `O_EXCL`，不覆盖已有文件。启用 `--files` 的文件服务时，截图和下载完成后自动快照为当前会话产物（受 `files.max_upload_bytes` 和 `files.max_session_artifacts` 限制）；发布失败会在工具结果中提示但保留工作区文件。`browser` 的 `eval` 与 `download` 即使在 `yolo` 下也要求确认，缺少交互审批通道时拒绝；`click`/`fill`/`press` 等表单操作在 `auto` 中自动放行，并在消费不可信输出后受污点审批约束；只读观察动作在污点轮次中免重复弹窗。任务取消或超时会终止整个进程组；启动时清理超过 1 小时的遗留 `.mote-screen-*`/`.mote-download-*` 临时目录。页面遇到登录、扫码、MFA 或人工验证时，模型可调用 `{"action":"handoff","value":"操作说明"}` 挂起并通过交互提问通知用户在可见 Chrome 窗口完成操作后继续；无交互通道（如单次 headless）下该动作会直接拒绝，远端无头部署仍需由部署方提供外部可交互会话。
