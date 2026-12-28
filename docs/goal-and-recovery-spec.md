# Mote `/goal` 长程自主模式与渐进式上下文恢复设计规范

> 面向 **Mote 2.4+** 内核（`internal/core/engine`、`internal/core/runtime`、`internal/transport/tui`）的长程无人值守任务架构规范。  
> 在 Mote 现有 `RunTurn`、`pruneToolResults`、`compact`、`max_output_continuation`、`checkpointSource` 与 `update_plan` 能力之上，补齐 **3 级渐进式 413 恢复**、**语义振荡检测**、**工具参数截断恢复**、**持久化 Goal Ledger** 与 **`/goal` 目标验收闭环**。

---

## 1. 背景与现状盘点

Mote 2.4.2 的单轮恢复机制包括以下能力。
- `max_output_tokens` 续写（默认 `MaxOutputContinuations = 2`）、`MaxOutputTokensBoost` 上限升级与回退、DeepSeek 思考截断不写空 assistant 消息保护；
- KV-Cache 友好的批量工具输出裁剪（`pruneToolResults`）与 7 段结构化非破坏性压缩（`compact`），带最近活跃文件快照回填与 `CompactMaxFailures = 3` 熔断；
- `tokenScale` EMA 动态估算校准与 `trace.Transitions` 状态转移记录。

针对 **超长程无人值守重构 / 过夜任务** 场景的 5 类核心挑战，本规范定义并落地以下闭环机制：
1. **外层目标验收闭环（`/goal`）**：单轮模型停止调用工具并不代表长程任务完成；由 `GoalRunner` 驱动多轮推进与独立 `VerifyCommand` 验收。
2. **413 上下文溢出 3 级降压**：避免单次 `compact()` 在超大上下文或摘要请求自身超限时直接失败，按零成本裁剪 → 标准压缩 → 折半预算兜底递进恢复。
3. **语义级死循环 / 振荡检测**：在“工具名 + 参数 + 结果连续 4 次完全一致”精确哈希之上，拦截同一错误指纹反复出现与热文件无进展反复编辑的 A→B→A→B 振荡。
4. **工具参数截断恢复与输出扩容**：`write_file` / `edit_file` 大参数触发输出上限截断时自动启用 `MaxOutputTokensBoost`（默认 `8192`）并引导模型拆分为小块增量编辑。
5. **抗压缩目标账本（Goal Ledger）**：跨多轮自动压缩持久保留原始约束、里程碑与死胡同记录，每次压缩后作为 `[Active Goal Ledger]` 重注上下文防止目标漂移。

---

## 2. 引擎层增强（`internal/core/engine`）

### 2.1 413 上下文溢出：3 级渐进式降压阶梯

遇到 `llm.ErrKindContextOverflow` 时，按从低成本到高成本依次尝试（每轮最多走完 1 轮完整阶梯，记录精确 `transition`）：

| 阶梯 | 动作 | LLM 成本 | 触发条件与行为 |
| :--- | :--- | :--- | :--- |
| **Level 1** | 激进工具输出裁剪（`pruneToolResultsAggressive`） | **0（毫秒级）** | 强制把除最近 2 轮外的全部成功工具输出置换为 `[old tool output omitted: ... spill_path=...]`；只要实际腾出字节 > 0，立即重试当前 step（`overflow_prune_retry`），不消耗摘要调用 |
| **Level 2** | 标准结构化压缩（`compact`） | 1 次摘要调用 | Level 1 无法腾出足够空间或重试后仍 413 时触发标准 `compact(..., "overflow")`（`overflow_compact_retry`） |
| **Level 3** | 分半截断兜底压缩（`compactWithInputLimit`） | 1 次降载摘要 | 若 Level 2 的摘要请求自身触发溢出/超长失败，自动将 `CompactInputChars` 减半（最低 8,000 chars）再试一次（`overflow_compact_halved_retry`），确保压缩器本身不死在 413 上 |

### 2.2 工具参数截断恢复 + 默认输出上限增强

1. **默认开启 `MaxOutputTokensBoost`**：`config.Default()` 中将 `MaxOutputTokensBoost` 设为 `8192`（原为 `0`），使小默认值配置在首次截断时可自动向上扩容（上限受 32,768 与回退保护约束）。
2. **截断工具参数引导**：当 `InvalidToolArgsError` 包含截断特征（`unexpected EOF` / `unterminated` / `EOF`）或上一轮 `StopReason` 为 `length`/`max_tokens` 时：
   - 最多允许 3 次恢复（`invalidToolRetries < 3`）；
   - 若尚未 boost 且配置允许，同步应用 `MaxOutputTokensBoost`；
   - 明确提示模型：“上次工具调用参数因输出上限被截断，请改用小块 `edit_file` / `apply_patch` 或分多次写入，不要在单次调用中输出超大内容。”（transition: `truncated_tool_args_retry`）。

### 2.3 语义级振荡 / 死循环保护（`semanticLoopGuard`）

保留现有精确重复检测（连续 4 次完全一致直接 `loop_detected`），在其之上增加**轻量语义振荡检测**：
- 追踪本轮内：
  1. **同一错误指纹重复**：提取每个失败工具结果的规范化首行错误签名（`toolName + normalizedFirstErrorLine`）；若同一错误指纹累计出现 **≥ 3 次**，先注入一次 `<system-reminder>` 提醒模型停下当前改法、重新检查根因（transition: `semantic_loop_nudge`，仅提醒一次）；若继续累计到 **≥ 5 次**，终止本轮并记 `StopReason = "loop_detected"`。
  2. **热文件无进展反复编辑**：若同一文件在未出现任何成功校验命令的情况下被连续编辑 **≥ 5 次**，同样触发一次思路切换提醒（`semantic_loop_nudge`）。

### 2.4 `TurnInput` 扩展字段

为支持 `/goal` 外层编排，在 `engine.TurnInput` 中增加轻量可选字段（零破坏）：
- `TimeoutSec int`：覆盖默认 `TurnTimeoutSec`（如单 cycle 15 分钟或由外层 context 控制）。
- `MaxCostUSD float64`：覆盖本轮/本目标的费用预算上限。

---

## 3. 运行时层：`GoalRunner` 与持久化 Goal Ledger（`internal/core/runtime`）

### 3.1 数据模型（`GoalSpec` & `GoalState`）

```go
type GoalSpec struct {
    SessionID       string
    Goal            string   // 用户原始目标（永不压缩失真）
    VerifyCommand   string   // 可选：验收命令，如 "go test ./..."
    MaxCycles       int      // 默认 8，上限 30
    MaxStepsPerTurn int      // 默认 120；agent.max_turns 为正数时取 max(MaxTurns, 120)
    MaxCostUSD      float64  // 可选：目标总费用预算（<=0 沿用全局配置）
    NoProgressLimit int      // 连续无进展熔断次数，默认 2
    ApprovalMode    string   // 可选：默认沿用当前会话模式
    AllowedTools    []string
    ApprovalHook    protocol.ApprovalHook
    AskHook         protocol.AskHook
}
```

`GoalState`（按 `sessionID` 挂载在 `Runtime` 上，并发安全，支持查询与取消）：
- `ID`, `SessionID`, `Goal`, `VerifyCommand`, `Status`（`running` / `completed` / `blocked` / `cancelled` / `budget_exceeded` / `max_cycles` / `interrupted`）
- `Cycle`, `MaxCycles`, `TotalSteps`, `TotalToolCalls`, `TotalCostUSD`
- `Milestones []string`（每个 cycle 完成的简明记录，最多保留 12 条）
- `DeadEnds []string`（验证失败或循环中断的错误摘要，最多保留 6 条，防止下轮重踩）
- `LastVerifyOK bool`, `LastVerifySummary string`, `LastError string`
- `StartedAt`, `UpdatedAt`

### 3.2 永不漂移的 Goal Ledger 注入

复用已有的 `rt.contextCheckpoint(ctx, sessionID)`（由 `Engine.compact` 每次压缩时固定写入 `[Runtime Checkpoint]`）：
- 当该 session 存在活跃 `GoalState` 时，`contextCheckpoint` 自动输出 `[Active Goal Ledger]` 区块：
  - `Goal`: 原始目标
  - `Progress`: `cycle X/N · $cost`
  - `Verify command`: 验收命令与最近一次结果
  - `Completed milestones`: 已完成里程碑列表
  - `Avoid repeating (failed attempts)`: 历史死胡同摘要
- 同时每个 cycle 的 `TurnInput.SystemExtra` 也附带精简的 Goal 约束提示，确保模型始终围绕最终目标与验收标准推进，即使经历多次压缩也绝不跑偏。

### 3.3 外层目标闭环与验收门（Verification Gate）

```text
Cycle 1..MaxCycles:
  1. 构造本 cycle prompt：
     - Cycle 1：原始目标 + 要求使用 update_plan 拆解并持续验证
     - Cycle k>1：上轮验收失败输出 / 剩余未完成 plan 步骤 / 继续推进指令
  2. 执行 r.RunTurn(...)，汇总 usage / cost / steps / modified files
  3. 检查终态中止条件：
     - ctx 取消 → status = cancelled
     - trace.StopReason == "cost_limit" 或累计费用 >= MaxCostUSD → status = budget_exceeded
     - 连续无文件修改且无新完成步骤达到 NoProgressLimit → status = blocked（防空转烧钱）
  4. 验收门（Verification Gate）：
     a. 检查会话 `PlanItems`：若仍有未进入终态（pending / in_progress）的步骤，记入下轮继续原因，不提前宣称完成；
     b. 若配置了 `VerifyCommand`：通过工作区安全执行（遵守 `Policy` / `Sandbox` 约束，超时 180s）跑验收命令：
        - 退出码 == 0 且无未完成步骤 → status = completed，退出循环；
        - 退出码 != 0 → 记录失败摘要到 `DeadEnds`，回灌输出进入下一 cycle；
     c. 若未配置 `VerifyCommand`：
        - 若模型自然完成（`end_turn` / `stop` / `stop_sequence`）且无未完成 plan 步骤且本轮不是 `max_turns` / `loop_detected` 截断 → status = completed；
        - 若因 `max_turns` 截断或仍有未完成 plan 步骤 → 自动续跑下一 cycle。
```

> **安全边界**：`VerifyCommand` 走工作区目录与沙箱环境执行（禁止绕过危险命令守卫，受保护凭据与环境过滤生效）；审批模式仍严格遵循当前会话设置（`auto` 或显式切换的 `yolo`），绝不私自提权。

---

## 4. TUI 与命令层（`internal/transport/tui`）

### 4.1 `/goal` 命令语法

- `/goal <目标描述>`：启动长程目标模式（自动按 `update_plan` 持续推进直到全部完成）
- `/goal --verify "<cmd>" [--cycles N] [--budget X] <目标描述>`：带自动验收命令与预算上限的目标模式
- `/goal status`：查看当前会话活跃/最近一次目标的进度、轮次、费用、里程碑与验证状态
- `/goal stop`：平滑中止正在运行的目标循环（与 `Esc` 取消联动）

### 4.2 状态栏与事件反馈

- 底部状态栏增加活跃目标胶囊：`goal 2/8`（`info` 色），与现有 `2 sub` / `1 agent?` 一致，全 ASCII 无歧义宽度；
- 每个 cycle 开始、验收通过/失败、自动续跑、目标完成或阻塞均通过标准 `EventNotice` 推送到 Transcript，清晰可追溯。

---

## 5. 测试与验收清单

1. **引擎单测**（`internal/core/engine/goal_recovery_test.go`）：
   - 413 溢出 L1 激进裁剪恢复（0 次摘要调用即可重试成功）；
   - 413 溢出 L1 不足 → L2 摘要 → L3 减半摘要兜底；
   - 工具参数截断（`unexpected EOF`）触发 `truncated_tool_args_retry` 与拆分引导；
   - 语义振荡检测：同一错误指纹连续出现触发 `semantic_loop_nudge`，继续无进展触发 `loop_detected`。
2. **运行时单测**（`internal/core/runtime/goal_test.go`）：
   - 验收门拦截：Cycle 1 验证失败 → 自动回灌失败日志 → Cycle 2 修复并通过验证 → `completed`；
   - `PlanItems` 未完成自动续跑下一 cycle；
   - 无进展熔断（连续无文件改动 + 验证失败 → `blocked`）；
   - `Goal Ledger` 写入 `contextCheckpoint`（压缩后目标与死胡同不丢失）；
   - 取消（`StopGoal` / context cancel）立即干净退出。
3. **TUI 单测**（`internal/transport/tui/goal_test.go`）：
   - `/goal` 参数解析（`--verify`、`--cycles`、`--budget`、引号处理）；
   - `/goal status` 与状态栏 `goal X/Y` 胶囊显示。
