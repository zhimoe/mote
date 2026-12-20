# 2.2.0 运行时修复记录

对应提交 `6126999`（Harness 审查修复）与 `0f97537`（TUI 统一底部状态栏），已随 Mote v2.2.0 发布。

- 配置缺失 allow_private_net 仍默认开启，显式 false 保留在序列化结果中（该字段始终写出）。浏览器调用参数不能覆盖宿主授权。部署方应明确配置网络边界。回归见 `TestPrivateNetDefaultAndOptOut`。
- 仅在活动注册表包含 tool_search 时生成检索说明，保留原有会话激活语义。自定义工具过滤器最终给模型的 schema 回归见 `TestCustomToolFilterSchema`。
- HTTP 队列正常快照增加 promoted_id。空串表示本次没有晋升，非空表示与后续 turn_id 对应的队列 ID。turn_start.payload.user_message_id 预留用户消息 ID，成功写入时复用。启动后钩子可拒绝，只有历史记录能确认已写入。resync_required 表示快照不可用。旧客户端可忽略新增字段。RPC 的消费路径不同。
- 托管 Python 在安装后与缓存命中时用 `-I` 和 `find_spec` 检查模块可发现性，异常通过 `Manager.Err` 或 `Provision` 返回。缓存损坏不主动清空共享环境。Node 缺工具链时保持可选且不标记就绪，清单缺失走安装流程。以上不保证二进制扩展可导入或文档可解析。
- 浏览器取消测试等子进程 PID 就绪才取消，启动上限十秒，取消返回上限五秒，另查子进程消失。修正的是测试时序。原先的 250ms 截止时间测试没有证明泄漏。
- TUI 底部状态栏统一为共享布局（模式 / 模型 / 目录与分支 / 后台与子代理徽标 / 上下文占比 / token 用量），窄屏按固定顺序降级且不换行，页脚不重复品牌与费用；回归见 [状态栏测试](../internal/transport/tui/statusline_test.go)。

回归运行 `go test ./... -count=1` 和 `go test ./internal/tools/browser -run CancellationKills -count=30`。协议联测见 `TestWebQueueReconnect`，环境损坏见 `TestDamagedEnvironment`。
