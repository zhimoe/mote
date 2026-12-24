# Mote 开发路线图

本页集中维护未完成的任务和验收条件。已交付能力见[架构](architecture.md)，已关闭问题和回归证据见[工程记录](engineering-history.md)。P0、P1、P2 表示优先级，未排期项目不承诺交付日期。

## 本地 CLI 与 TUI

- [x] **P1 S04 交互设置**（并入 [Harness 演进计划](plans/2026-12-17-harness-evolution.md) M2 并于 2.2.0 交付）。新增 `/settings`，集中查看与修改模型、推理强度、审批模式、思考显示、工具输出折叠、主题与输入历史开关，验证作用范围、生效时间、`s` 保存与 Esc 零副作用取消；回归见 [TUI P0 回归](../internal/transport/tui/harness_p0_test.go)。
- [x] **C07a ACP 图片能力协商**。`initialize` 声明 `promptCapabilities.image=true`；`session/prompt` 解析 `image` 内容块并传给运行时，校验 MIME、base64、最多 4 张和 20 MiB 上限，拒绝不支持的块且不泄露数据（[ACP 回归](../internal/transport/acp/images_test.go)）。
- [x] **C07c 大会话搜索性能**。TUI `/search` 改走 `Store.SearchBranch`：SQLite 使用 `search_text` 预计算列 + FTS5 trigram 索引（≥3 字符词项）和短词 `instr` 回退，只扫描活动分支；旧库启动时回填并重建索引。回归见[分支搜索测试](../internal/store/search_branch_test.go)与[大会话测试/基准](../internal/store/search_perf_test.go)（2000 条、约 4 MiB 会话稀有词约 6.8 ms、短词约 12.4 ms）。
- [ ] **C07b Windows 原生控制台粘贴与取消**。已实现多行粘贴的剪贴板前缀检测（含 CRLF 的额外 LF 处理）和信号形式 `Ctrl+C` 转取消键，回归见 [TUI 粘贴与取消测试](../internal/transport/tui/paste_test.go)；仍需在真实 Windows CMD/conhost 手工复测粘贴与取消（清单见 [TUI 命令](tui-commands.md#windowscmd)）。
- [ ] 批量委派（并入 [Harness 演进计划](plans/2026-12-17-harness-evolution.md) M8）。基于[单任务工作树审查](agents.md)，验证并发上限、部分失败、同文件冲突和逐项确认。不得自动覆盖父目录未提交的内容。

## 单工作区服务

以下编号与[云端实施方案](plans/2026-12-15-cloud-agent.md)一致。G1 文件限制、G2 同会话排队、G3 服务探针和指标、G4 文件分析与文档生成、G5 输出与清理验证已交付；G6 未完成。现有接口见 [Web API](web-api.md)。

- [x] G4 DOCX、PPTX 和 PNG 图表生成；Python 回归覆盖 20 MiB 样本在根目录与模拟上传目录求和一致（[test_documents.py](../examples/office/test_documents.py)），Go 回归覆盖 20 MiB HTTP 上传、发布与重启后下载摘要一致（[large_file_test.go](../internal/transport/httpapi/large_file_test.go)）。见[分析示例](../examples/office/analysis.md)。
- [x] G5 进程组取消/超时、长命令取消、浏览器取消与遗留目录清理、输出事件每通道 64 KiB 截断和 `tool_output_delta` 脱敏均有回归；见 [proc 测试](../internal/proc/proc_test.go)、[终端测试](../internal/tools/coding/terminal_test.go)、[流式输出预算](../internal/tools/coding/stream_test.go)、[浏览器清理](../internal/tools/browser/delivery_test.go) 与 [输出脱敏](../internal/core/engine/output_redaction_test.go)。
- [ ] G6 用可选检索 MCP 检查项目资料的权限与来源。Windows 原生无沙箱模式由现有平台行为和 CI 覆盖；原生 OS 沙箱明确不做。
- [x] P1 浏览器。并行会话隔离、持久 Chrome Profile（`--restore`）、跨 Runtime 任务标签页隔离、原生 `observe="auto"` 与 SOP 录制、取消/超时进程组清理、截图与下载的审批和 Web 产物交付，以及本地交互式人工接管 `action="handoff"` 均已交付并有回归（[Profile 与接管测试](../internal/tools/browser/profile_test.go)）；远端无头部署的外部接管会话由部署方按需提供。
- [x] P1 远程 MCP。按工作区保存 OAuth 凭据，`mote mcp login/logout/status` 管理；模拟授权服务验证受保护资源与授权服务器发现（含 `WWW-Authenticate` 回退）、动态客户端注册、PKCE S256、资源绑定、过期/401 续期和撤销。参见 [配置说明](configuration.md#远程-mcp-oauth) 与 [MCP OAuth 回归](../internal/mcp/oauth_test.go)。

## 独立 Web 平台

以下平台建设任务由独立控制面 `platform/gateway` 与 `cmd/mote-gateway` 承担；`mote serve` 本身仍只面向一个受信任工作区。接口与边界见[多租户网关](gateway.md)。

- [x] W1/W3 独立网关身份、归属、配额、SSE 重连和审批代理。已交付注册/登录（Bearer 与 HttpOnly `SameSite=Strict` Cookie）、租户与角色 RBAC、会话归属、工作区配额（会话/存储/每日提示/上传）、SSE `Last-Event-ID` 透传、`/state` 刷新重建交互归属、审批/问答代理；跨账号与跨租户拒绝有回归。
- [ ] W2 每工作区独立容器、密钥和卷，限制出口与资源。已交付 Docker 运行器（独立容器/命名卷、回环端口、CPU/内存/PID 限制、cap-drop、只读根、tmpfs、快照/恢复命令、`/readyz` 等待）；待完成真实容器环境的端到端、出口网络策略、空闲快照/唤醒调度和并发路由压测。
- [ ] W4 对象存储直传、扫描、归档和预览。已交付本地对象存储、短期签名直传/下载、上传与产物归档、摘要校验和配额；待完成 S3/OSS 后端、恶意文件扫描、预览界面与多实例压力测试。

## 扩展与协议

- [ ] P2 插件管理。定义清单、稳定 ID、版本与权限，验证本地安装、启停与旧插件兼容性（重载失败保留旧版已交付并有回归）。
- [ ] P2 SDK。对照 Go、Python、HTTP 和 RPC 的逐轮配置、审批、诊断、事件与错误，补齐跨客户端契约测试。
- [ ] P2 运维。验证审计导出、跨实例指标和故障定位，整理容量测试与恢复手册。

## Harness 演进

编号与[调研记录](research/2026-12-17-agent-harness-research.md)和 [Harness 演进计划](plans/2026-12-17-harness-evolution.md)一致。P0 先补齐提交 / 队列契约、TUI 可控性与上下文韧性；P1 再扩展流式工具、Hook 生命周期、协议面、TUI 控制器与多代理协作；P2 按需立项。

- [x] **P0 M1** 统一提交 / 队列契约与可编辑队列。`Runtime.SubmitInput` 集中忙碌判定、插话 / 排队 / 拒绝与幂等冲突；队列支持编辑、撤回、清空与 revision；取消流式轮次保留部分文本、审批 provenance 已交付。回归见[提交与队列](../internal/core/runtime/submit_queue_test.go)、[HTTP 队列](../internal/transport/httpapi/queue_update_test.go)与[引擎恢复](../internal/core/engine/harness_p0_test.go)；HTTP 持久队列 / RPC 仍沿用原 job / broker 调度适配。
- [x] **P0 M2** TUI 最小交互集。持久输入历史、`Ctrl+R` 历史搜索、`Ctrl+G` 外部编辑器、`/transcript` 阅读态、`/settings`（含 S04）与审批全屏 / 结构化原因已交付，见 [TUI P0 回归](../internal/transport/tui/harness_p0_test.go)。
- [x] **P0 M3** 上下文阶梯、Token 估算、恢复状态与 Prompt 缓存前缀。显式 transition 记录、max output 续写、压缩熔断、Unicode / 图片估算与校准、工具结果预算与持久化替换记录、结构化摘要与 checkpoint 重注、稳定 System / 工具前缀与缓存观测已交付，见[引擎 P0 回归](../internal/core/engine/harness_p0_test.go)与[工具排序测试](../internal/tools/registry_order_test.go)。
- [ ] **P1 M4** 流式工具执行与工具级中断 / 并发。实验开关下提前执行只读并发安全工具，保持审批与顺序不变量；补充 `ConcurrencySafe(args)`、`InterruptBehavior` 与失败隔离。
- [ ] **P1 M5** Hook 生命周期契约与审批 provenance。10 个版本化事件、失败策略、上下文注入、配置代际快照、异步观察与逐次审计。
- [ ] **P1 M6** 协议、会话面一致性与 ACP 补齐。共享 `SessionService` / 事件投影、协议 fixtures、启用保留事件、ACP fork / 命令广播 / 上下文用量与子代理审批转发。
- [ ] **P1 M7** TUI 控制器分层与键位表。无 Bubble Tea 依赖的 reducer、键位注册表与模态优先级；M7a 未随 P0 完成，留待 P1。
- [ ] **P1 M8** 子代理指挥中心与批量委派。统一工作台、`spawn_agent` 批量形式、worktree 元数据跨重启与可选停滞提醒；不自动合并。
- [ ] **P2 M9** Planner / Executor 双角色模型（按需立项）。
- [ ] **P2 M10** 显式记忆。个人级显式记忆已交付（`internal/memory` 持久化至 `~/.config/mote/memories.json`，提供 `memory` 增查删工具、按重要度注入 `<personal_memory>`、30 条 / 4 KiB 预算与凭据自动拦截，配套 `search_sessions` 检索本工作区历史会话，回归见[个人记忆测试](../internal/memory/memory_test.go)）；项目级作用域记忆按需立项，不做自动抽取。

## 明确不做（非目标）

- Windows 原生 OS 沙箱（AppContainer、Restricted Token、NTFS ACL 改写、WFP 防火墙规则）：不做，也不排期。原生 Windows 依赖应用层策略、审批以及 `no_network=true` 的失败关闭；需要 OS 级隔离时使用 WSL2（Linux `bwrap`）或容器。详见[执行环境与验收](configuration.md#执行环境与验收)。

## 未排期

- [ ] LSP 暂缓。先统计现有 grep、局部读取和编译验证难以解决的定位任务，再评估按需接入。暂不增加独立符号工具组。
- 收集实际需求后评估 AST、统一忽略规则、PR 自动化、Windows ConPTY、完整日志留存、长期记忆、混合检索、定时任务、可编辑产物版本和批量研究。历史设计取舍见[能力对照](engineering-history.md#manus-与-chatgpt-能力对照)。
