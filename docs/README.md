# Mote 文档

首次运行请从[构建与登录](../README.md#quick-start)开始。在仓库根目录运行 `./bin/mote` 进入终端，或运行 `./bin/mote serve` 启动内嵌 Web。下文用 `mote` 表示已加入 PATH 的可执行文件。当前文档对应 **Mote 2.4.0**。

## 按任务查找

| 我想做什么 | 阅读入口 |
|---|---|
| 配置模型、项目权限和运行环境 | [配置、信任与沙箱](configuration.md) · [环境变量](configuration.md#环境变量) · [配置样例](../config.example.json) |
| 处理 PDF、Word、Excel、PPT 或准备 Python/Node 环境 | [共享运行环境与内置技能](configuration.md#运行参数) |
| 用终端改代码、附加文件和恢复会话 | [TUI 命令](tui-commands.md) · [修改与回退](tui-commands.md#本地修改与回退) |
| 运行长程无人值守重构或带验收门的自主目标 | [`/goal` 命令](tui-commands.md#计划审查任务子代理) · [自主目标与恢复规范](goal-and-recovery-spec.md) |
| 使用持久化 Chrome 浏览器自动化或跨会话记忆 | [浏览器与个人记忆](configuration.md#运行参数) · [浏览器验收](configuration.md#执行环境与验收) |
| 编写脚本、获取结构化结果或连接编辑器 | [命令行与脚本](cli.md) |
| 让子代理并行工作并审查合并 | [子代理与工作树](agents.md) |
| 启动服务、排队、接收事件或处理审批 | [Web Terminal 与 HTTP API](web-api.md) |
| 为多个租户部署独立网关、对象存储和容器 worker | [多租户网关](gateway.md) |
| 排查服务不可用或请求延迟 | [探针](web-api.md#文件容量与服务探针) · [指标与请求关联](web-api.md#运行指标与请求关联) |
| 分析 PDF 或表格、生成报告 | [只读分析示例](../examples/office/analysis.md) · [CSV 月结报告](web-api.md#文件与月结报告) |
| 在应用中嵌入 Mote | [Go、Python 与 TypeScript SDK](sdk.md) |
| 开发扩展或组合工具 | [JS/TS 插件](plugins.md) · [Codemode](codemode.md) |

## 设计与进度

- [架构](architecture.md)说明当前实现、模块职责和事件格式。
- [TUI 活动展示与两级展开规范](tui-activity-spec.md)定义思考图标（`✧`/`✦`）、9 类工具分组、并行进度、子代理树、重轮次自动收起与两级鼠标点击钻取规范。
- [自主目标循环与上下文恢复规范](goal-and-recovery-spec.md)定义 `/goal` 多轮自主执行、验收门、Goal Ledger 抗压缩漂移、三级 413 溢出恢复、截断参数自愈与语义震荡守卫。
- [2.2.0 运行时修复记录](harness-review.md)汇总队列晋升、配置默认值、运行环境校验与工具指南的审查修复和回归入口。
- [全仓工程化审计与分批验收计划](plans/2026-12-18-engineering-audit.md)列出 29 项 P0–P3 问题、源码位置、最小修复方案和验收标准。
- [开发路线图](runtime-roadmap.md)集中记录未完成项和验收条件。
- [Slash 命令与 Help 改进计划](plans/2026-12-15-slash-plan.md)说明终端帮助、启动方式和拟新增的交互入口。
- [云端实施方案](plans/2026-12-15-cloud-agent.md)区分现有服务与独立平台控制面。
- [工程验收与历史评审](engineering-history.md)保留已关闭问题、回归证据和能力对照。
- [Codex / Claude Code / Agy 调研](research/2026-12-17-agent-harness-research.md)对照功能清单、TUI 交互与 Harness 设计，给出 Mote 演进工作包。
- [Harness 演进与 TUI 可控性计划](plans/2026-12-17-harness-evolution.md)把调研的 M1–M10 工作包落成 P0/P1/P2 实施顺序、接口设计与验收。
- [CLI 里程碑](plans/2026-12-12-cli-tui-parity.md)与[桌面宿主提案](plans/2026-12-13-desktop-host-api.md)记录当时的设计背景。跨工具测评已迁至独立仓库 `agent-eval`。

## 维护与验证

按 [CI 工作流](../.github/workflows/ci.yml) 准备 Go、Python、Node 及检查工具，在 `sdk/typescript` 运行 `npm ci`。从仓库根目录运行 `./scripts/check-fast.sh` 快速检查格式、包依赖、协议、文档和 SDK。传入基线提交（例如 `./scripts/check-fast.sh origin/main`）可同时检查新增的 Go 错误忽略。完整测试见[分批验收记录](plans/2026-12-18-engineering-audit.md#每批验证)。

公开行为变更时更新对应指南。新增任务写入路线图，完成后将验证证据移入工程记录。历史提案保留当时的设计假设。以下命令从仓库根目录运行，协议测试会解析架构文档中的事件示例。

```sh
python3 -B -m unittest discover -s scripts
for doc in README.md docs/*.md docs/plans/*.md docs/research/*.md; do
  python3 scripts/verify-refs.py "$doc" || exit 1
done
go test ./internal/protocol
```

发布版本运行 `./scripts/release.sh X.Y.Z`。脚本会更新版本号、运行 Go、Python 与 TypeScript SDK 测试、构建 macOS arm64、Linux amd64 与 Windows amd64 二进制及校验和，推送标签并创建 GitHub Release。支持 `--dry-run`、`--skip-tests` 和 `--notes-file`。
