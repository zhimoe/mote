# Mote JS/TS 插件开发指南（MoeJS Runtime）

> [独立工作树](tui-commands.md#后台代理协作)使用单独的工具列表。子代理无法调用父目录注册的插件工具或 MCP 工具。需要这些工具时，可在父会话审查合并后执行。

Mote 内置纯 Go 的 **MoeJS**（`github.com/MoeForge/moejs`）沙箱运行时，无需 Node.js、无需 CGO，即可直接加载并执行第三方 **JavaScript (`.js`)** 与 **TypeScript (`.ts`)** 插件。

通过插件，第三方开发者可以在不重新编译 Mote 二进制的前提下扩展：
- **自定义工具（Tools）**：供 LLM 在对话中直接调用（CLI、Web Terminal、HTTP API、Python SDK、ACP 全部共享）。
- **生命周期钩子（Hooks）**：在用户输入前、工具执行前/后、回合结束时进行拦截、风控审计或策略增强。
- **自定义斜杠命令（Slash Commands）**：在 TUI 中直接通过 `/<name>` 执行快捷脚本。

---

## 1. 运行模型与安全沙箱

每个插件文件都会在独立的 `moejs.Runtime` 实例中运行，具备以下隔离保证：

| 维度 | 机制与默认配置 |
| :--- | :--- |
| **进程与依赖** | 纯 Go 进程内执行，零 CGO，不依赖本机 Node.js |
| **内存上限** | 每个插件独立堆配额，默认 `64 MB`（`plugins.memory_limit_mb`），超限立即中断 |
| **超时中断** | 每次初始化、工具调用、钩子回调均受 `context` 超时控制，默认 `30s`（`plugins.timeout_sec`），防死循环 |
| **禁用动态代码** | `DisableDynamicCode: true`，禁止插件内使用 `eval()` 与 `new Function()` |
| **最小权限** | 插件默认**没有**宿主机文件系统、环境变量或网络访问权限 |
| **输出污点与脱敏** | 插件工具的输出经过密钥脱敏，成功结果由 `<untrusted-data>` 标记为不受信任的数据 |
| **工作区信任门控** | 项目级 `.mote/plugins/` 仅在用户显式执行 `mote trust` 或传入 `--trust` 后才会加载 |

---

## 2. 插件发现目录与配置

Mote 会按顺序自动扫描以下目录中的 `.js` 与 `.ts` 文件：

1. **全局插件目录**为 `~/.config/mote/plugins/`（或 `$MOTE_CONFIG_DIR/plugins/`）。
2. **项目插件目录**（需先信任工作区）：`<workspace>/.mote/plugins/`
3. **自定义目录**：在 `config.json` 中通过 `plugins.dirs` 追加。

`config.json` 相关配置项：

```json
{
  "plugins": {
    "enabled": true,
    "dirs": ["~/my-team-plugins"],
    "memory_limit_mb": 64,
    "timeout_sec": 30
  }
}
```

### 信任项目插件并验证加载

```bash
# 1. 信任当前工作区（允许加载 .mote/plugins/）
mote trust .

# 2. 查看已加载的插件、注册的工具、钩子与命令
mote plugins --trust

# 3. 完整体检
mote doctor --trust
```

在交互式 TUI 或 HTTP 服务运行期间，修改插件代码后无需重启，直接热重载：
- TUI 中输入：`/reload`
- HTTP API：`POST /api/v1/reload`

---

插件名取文件名去掉扩展名，跨目录不能重复。插件工具不能占用已有工具名或 mcp__ 前缀，插件命令之间不能重名。工具风险只接受 read、write、exec，省略时为 exec。user_prompt 与 before_tool 钩子抛出异常时拒绝当前操作。插件可读取传给钩子的原始参数，只加载受信任的扩展。Go SDK 的 DisableTools 关闭默认工具、JS/TS 插件与 MCP，仍可手动注册 SDK 工具。

## 3. 插件宿主 API 参考（全局对象 `mote`）

插件初始化时可直接访问全局对象 `mote`，提供 4 个核心方法：

### 3.1 `mote.registerTool(definition)`

向 Agent 注册一个新工具，LLM 会自动在 `tools` 列表中看到它。

```js
mote.registerTool({
  name: "calc_tax",                 // 必填：唯一工具名
  description: "计算含税金额",       // 工具描述，供模型决策
  riskLevel: "read",                // 可选："read" | "write" | "exec"（默认 "exec"）
  parameters: {                     // JSON Schema 参数定义
    type: "object",
    properties: {
      amount: { type: "number", description: "不含税金额" },
      rate:   { type: "number", description: "税率，如 0.13" }
    },
    required: ["amount"]
  },
  execute: function (args) {
    const rate = typeof args.rate === "number" ? args.rate : 0.13;
    const total = Number(args.amount) * (1 + rate);
    // 可返回字符串，或任意可 JSON 序列化的对象/数组
    return {
      amount: args.amount,
      rate: rate,
      total: Number(total.toFixed(2))
    };
  }
});
```

> **提示**：`riskLevel` 会直接参与 Mote 的权限策略引擎（`auto` / `yolo`，以及只读的 `plan`）：
> - `"read"`：默认免审批放行，也可在 plan 模式下运行。
> - `"write"` / `"exec"`：在 `auto` 模式下普通工作区操作自动放行，敏感路径、破坏性命令和显式 ask 规则仍需要审批；在 `plan` 模式下会被拒绝。审批结果会记入安全审计日志。

### 3.2 `mote.on(eventName, handler)`

注册生命周期钩子。支持的事件如下：

| 事件名 | Payload 字段 | 返回值约定 |
| :--- | :--- | :--- |
| `user_prompt` | `{ session_id, prompt }` | 返回 `{ block: true, reason: "..." }` 可拦截本次用户输入；钩子在 `turn_start` 发出后执行，拦截后该轮用户消息不会写入会话历史（`turn_start.user_message_id` 仅预留） |
| `before_tool` | `{ session_id, tool, args }` | 返回 `{ block: true, reason: "..." }` 可拦截本次工具调用并写入审计日志 |
| `after_tool` | `{ session_id, tool, is_error, duration }` | 仅通知观察（忽略返回值） |
| `stop` | `{ session_id, stop_reason }` | 仅通知观察（忽略返回值） |

示例：禁止 Agent 执行 `git push --force`：

```js
mote.on("before_tool", function (ev) {
  if (ev.tool === "run_command" && ev.args && typeof ev.args.command === "string") {
    const cmd = ev.args.command;
    if (cmd.includes("git push") && (cmd.includes("--force") || cmd.includes(" -f"))) {
      return {
        block: true,
        reason: "安全策略插件禁止执行强制推送（git push --force）"
      };
    }
  }
  return { block: false };
});
```

### 3.3 `mote.registerCommand(definition)`

注册 TUI 斜杠命令（例如 `/changelog`）：

```js
mote.registerCommand({
  name: "hello",
  description: "打印插件欢迎语",
  handler: function (arg) {
    return "Hello from MoeJS plugin! args=" + (arg || "(none)");
  }
});
```

### 3.4 `mote.log(...args)`

向宿主日志回调输出调试信息。

---

## 4. 完整示例插件

仓库中已内置两个可直接复制使用的示例插件：

1. JavaScript 示例演示工具执行前的命令检查、估算工具与自定义斜杠命令。 [git_guard.js](../examples/plugins/git_guard.js)
2. TypeScript 示例演示版本号递增工具和发布检查清单命令。MoeJS 直接加载 `.ts` 文件。 [release_helper.ts](../examples/plugins/release_helper.ts)

### 快速试用

```bash
mkdir -p .mote/plugins
cp examples/plugins/git_guard.js .mote/plugins/
cp examples/plugins/release_helper.ts .mote/plugins/

mote trust .
mote plugins --trust
```

---

## 5. 常见问题与最佳实践

1. **插件报错怎么排查？**
   运行 `mote plugins --trust` 或 `mote doctor --json --trust`，如果编译或初始化失败，启动会返回插件路径与错误。只对已审查的项目使用 --trust。
2. **需要访问外部 HTTP API / 数据库 / 本地软件怎么办？**
   插件定位为轻量、纯计算、强隔离的扩展（策略拦截、格式化、业务规则、快捷工具）。涉及网络、数据库、Office/桌面自动化等重 I/O 能力，请使用 **MCP Server**（`mcp_servers` 配置）与插件配合。
3. **跨插件状态隔离**：
   每个文件对应一个独立的 `moejs.Runtime`，不同插件之间无法互相篡改全局对象，重载会先在独立注册表中初始化新插件。文件加载、编译、初始化或名称校验失败时保留旧插件。已在执行中的调用可继续持有原来的运行时。
