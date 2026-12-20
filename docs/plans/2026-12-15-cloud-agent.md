# 本地 TUI 与云端文件分析实施方案

本地终端和内嵌 Web 共用执行引擎和文件分析工具。每个 `mote serve` 实例仍只支持一个受信任工作区；独立 Web 平台基础控制面已实现于 `platform/gateway`（见[多租户网关](../gateway.md)），生产运维项与任务状态统一维护在[开发路线图](../runtime-roadmap.md)。

## 内核能力与状态

编号与[开发路线图](../runtime-roadmap.md)一致。

| 编号 | 状态 | 能力与验收 |
|---|---|---|
| G1 | 已交付 | 上传、发布、挂载注册和托管文件清理。默认单文件 8 MiB，每会话共 32 项。编辑与回退有独立限制。[文件接口](../web-api.md#文件与月结报告) · [服务测试](../../internal/transport/httpapi/cloud_test.go) |
| G2 | 已交付 | 忙时拒绝、插话或排队。SQLite 恢复未领取任务，已开始的中断任务需核对副作用后显式重试。[队列测试](../../internal/transport/httpapi/queue_test.go) |
| G3 | 已交付 | 存活与就绪探针、令牌保护的指标、请求关联和结构化日志。[运维说明](../web-api.md#运行指标与请求关联) · [指标测试](../../internal/transport/httpapi/metrics_test.go) |
| G4 | 已交付 | TUI 和 Web 共用的只读 MCP（CSV、XLSX、文字 PDF），写操作办公 MCP 支持 DOCX、PPTX、PNG 柱状/折线/饼图和 CSV 月结报告；Python 验证 20 MiB 样本根目录与模拟上传目录求和一致（`settlement` 输入另限 8 MiB），Go 验证 HTTP 上传/发布/重启后 20 MiB 下载摘要一致。[分析示例](../../examples/office/analysis.md) · [Python 回归](../../examples/office/test_documents.py) · [Go 大文件回归](../../internal/transport/httpapi/large_file_test.go) |
| G5 | 已交付 | 前台命令输出、后台输入管道、Unix PTY 与有界日志；进程组取消/超时、长命令取消、浏览器取消与遗留临时目录清理、输出事件每通道 64 KiB 截断和脱敏均有回归。[交互终端](../tui-commands.md#交互终端) · [终端测试](../../internal/tools/coding/terminal_test.go) · [流式输出预算](../../internal/tools/coding/stream_test.go) · [浏览器清理](../../internal/tools/browser/delivery_test.go) · [输出脱敏](../../internal/core/engine/output_redaction_test.go) |
| G6 | 未完成 | 待办为用可选检索 MCP 验证项目资料的权限与来源。Windows 不提供原生 OS 沙箱且明确不做（非目标）；无沙箱降级/拒绝行为由现有 CI 覆盖。 |

Python 异步 HTTP 客户端支持审批、队列、文件和 SSE 续传，已作为配套能力交付，不单独占用 G 编号。见 [SDK 示例](../sdk.md#异步接入) 与[联测](../../sdk/python/tests/test_http.py)。

## 拟议平台职责

```mermaid
flowchart LR
    TUI[本地终端] --> Local[本地 Mote]
    UI[浏览器] --> Gateway[认证与流式网关]
    Gateway --> Router[工作区调度器]
    Router --> Worker[独立工作区中的 mote serve]
    Gateway --> Store[对象存储]
    Worker --> MCP[文件分析 MCP]
    Local --> MCP2[本地文件分析 MCP]
```

### W1 身份与配额

平台维护用户、工作区、会话、文件和用量的归属。创建、审批、下载和断线重连时都校验归属。浏览器只持有平台登录凭证。每个实例的独立服务令牌留在网关与执行环境中。将并发、存储和模型费用按工作区计量，独立验证超额拒绝。

**基础实现已交付**（`platform/gateway`）：用户/租户/成员角色、会话归属、工作区会话/存储/每日提示/上传配额与用量接口，跨账号访问与配额拒绝有[回归](../../platform/gateway/gateway_test.go)。模型费用计量与外部计费系统仍待接入。

### W2 工作区生命周期

为互不信任的工作区分配独立容器或虚拟机、卷、配置和密钥。限制 CPU、内存、进程数量和网络出口。在实际运行环境验证[沙箱](../configuration.md#执行环境与验收)。同一工作区只允许一次唤醒。等待 `/readyz` 成功后再切换路由。

**基础实现已交付**：`DockerRunner` 为每工作区创建独立容器与命名卷，限制 CPU/内存/PID、cap-drop、只读根、tmpfs 和回环端口，支持 `/readyz` 等待、快照/恢复命令和销毁；参数由[运行器测试](../../platform/gateway/runner_test.go)验证。真实容器环境端到端、出口网络策略、空闲快照/唤醒调度与并发路由压测仍待完成。

回收前确认没有活动轮次或排队工作，保存一致的 SQLite 备份、文件卷和产物。恢复时沿用原绝对工作区路径，核对会话、下载摘要和任务状态。浏览器断开连接本身不触发销毁。

### W3 流式网关

优先使用 HTTP 提交与 SSE 订阅。保存每个会话最后处理成功的事件序号，重连时传 `Last-Event-ID`。刷新后查询 `/state` 恢复待审批和待答问题。按交互 ID 转发到 `/api/v1/approvals/{id}` 和 `/api/v1/asks/{id}`。需要 WebSocket 时由网关获取单次连接票据。完整路径见[会话与轮次](../web-api.md#会话与轮次)。

**基础实现已交付**：`/api/workspaces/{wid}/sessions/{sid}/events` 透传 SSE 与 `Last-Event-ID`，`/state` 与 SSE 记录待审批/待答归属，审批/问答代理校验调用者拥有该交互；重复或他人交互返回 404。WebSocket 代理仍未实现，客户端使用 HTTP + SSE。

### W4 文件与预览

浏览器通过短期授权直传对象存储。平台校验大小、格式、配额和扫描结果，将文件放到工作区 `inputs/`，按 SHA-256 注册。注册仍受实例文件限额约束。分析时先看元数据，再按页、表格区域或列聚合。轮次结束后列出产物、校验摘要并归档。下载和预览前重新校验归属。

**基础实现已交付**：本地 `ObjectStore`（可替换为 S3/OSS）、签名直传与下载 URL、上传/确认、产物归档和按会话归属下载；校验大小与 SHA-256，下载支持 ETag/304。恶意文件扫描、预览界面、对象生命周期与多实例一致性仍待完成。

### W5 客户端选型

独立网关以 Go 实现于 `platform/gateway` 与 `cmd/mote-gateway`，与内核共享进程模型和 SQLite 驱动，不引入 Python 控制面运行时；浏览器只使用网关 API，不直接持有 worker 令牌。其他客户端仍可通过 HTTP + SSE 接入。

## 分阶段验收

1. 在一个工作区用相同的 20 MiB 样本检查 TUI 和 Web 的汇总结果。刷新后核对下载摘要。配置和操作见[文件分析示例](../../examples/office/analysis.md)。
2. 使用两个独立账号验证跨工作区读取、审批与下载均被拒绝。销毁并恢复执行实例，核对历史记录和产物。
3. 以至少 20 个并发活跃工作区为压测目标。检查路由、资源回收、配额拒绝和故障重试，记录实测结果后再决定发布范围。

[原始草案](archive/mote_cloud_agent_plan.md)保留早期选型、时间估算和风险清单，供追溯。
