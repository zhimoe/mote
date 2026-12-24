# Go、Python 与 TypeScript SDK

Mote 提供四类嵌入方式：Go 进程内嵌入、Python 同步与异步 HTTP/子进程客户端、TypeScript HTTP/子进程/网关客户端，以及面向多租户部署的网关客户端。它们共享同一份事件、审批与错误契约；SDK 版本随 Mote 发布同步（当前 `2.4.0`，由 `scripts/release.sh` 与 Mote 版本一起更新）。

| 传输 | Python | TypeScript | 适用场景 |
|---|---|---|---|
| `mote serve` HTTP + SSE | `MoteHTTPClient`、`AsyncMoteHTTPClient` | `MoteClient` | Web 后端、worker、边缘运行时调用单个受信任工作区 |
| `mote rpc` 子进程 JSON-RPC | `MoteSubprocessClient` | `MoteRpcClient`（`mote-sdk/rpc`） | 在业务进程内直接嵌入智能体，使用自定义审批/提问回调 |
| `mote-gateway` 多租户控制面 | `MoteGatewayClient` | `MoteGatewayClient` | 多租户云端运行时、对象存储、配额与隔离工作区 |
| Go 进程内嵌入 | — | — | 直接链接 `pkg/mote` |

## 从 followup 迁移

旧版 followup 在上一轮失败或取消后保留消息，等待成功轮次才自动消费。需要在取消当前轮次后继续执行的独立任务，请显式排队。HTTP 客户端可使用以下调用。

- Python 同步客户端使用 `client.run_turn(session_id, "整理结论", wait=False, queue_mode="enqueue")`，异步客户端在调用前加 `await`。
- TypeScript 使用 `await client.prompt(sessionId, "整理结论", { wait: false, queueMode: "enqueue" })`。

HTTP 事件对象原样透传 `queue_update.promoted_id` 与 `turn_start.user_message_id`：客户端可用它们在队列项晋升时替换对应条目，并在持久历史到达后按用户消息 ID 去重；字段语义与失败时的 `resync_required` 见 [Web API](web-api.md#排队重试与重连)。

## Go 嵌入

[Go SDK](../pkg/mote/sdk.go) 提供会话创建、查询、历史消息、分支、压缩、回退和诊断。上传、产物列表和下载需要设置 `EnableFiles` 并保留内置工具。可运行的外部模块示例见 [SDK 测试](../pkg/mote/sdk_test.go)。

## Python SDK

需要 Python 3.10 或更高版本。在仓库根目录安装：

```sh
python -m pip install ./sdk/python
# 异步客户端额外需要 httpx
python -m pip install './sdk/python[async]'
```

同步 HTTP 客户端与子进程客户端无第三方依赖；异步客户端按需使用 `httpx`。

### 一站式流式轮次

`run()` 捕获会话游标、提交 `wait=false` 轮次、消费 SSE 事件，并在回调中回应审批与提问，返回 `TurnResult`（`text`、`thinking`、`tool_calls`、`usage`、`trace`、`stop_reason` 与 `ok`）。未提供 `on_approval` 时默认拒绝；回调抛错会带着原因拒绝，而不是让服务端一直等待。

```python
from mote_sdk import MoteHTTPClient

client = MoteHTTPClient("http://127.0.0.1:4096", bearer_token)
session = client.create_session("Support Agent")

result = client.run(
    session["id"],
    "检查失败测试并给出修复",
    on_event=lambda event: print(event["type"]),
    on_approval=lambda req: req["risk_level"] == "read",
    on_ask=lambda req: "blue",
)
print(result.text, result.tool_calls, result.stop_reason, result.ok)
```

`MoteHTTPClient` 覆盖全部 `mote serve` 接口：`capabilities`、`models`、`doctor`、`audit`、`reload`、`switch_model`、`set_mode`、`set_effort`、会话增删改查、消息/追踪/状态、队列查看/编辑/撤回/清空（含 revision）、`retry`、`followup`、`steer`/`cancel`、`wait_for_turn`、`changes`/`diff`/`preview_rewind`/`fork`/`rewind`/`compact`/`export_session`、子代理、上传/注册输入/产物/下载。`stream_events(session_id, last_event_id, reconnect=True)` 支持 `Last-Event-ID` 续传与指数退避；`cancel`、上传与队列接口语义与 HTTP API 一致。

### 异步接入

同步 `run_turn` 默认等待完成，异步 `run_turn` 默认 `wait=False`。异步 `run()` 接受同步或异步回调；长连接提前退出时用 `aclosing` 释放连接。

```python
from contextlib import aclosing
from mote_sdk import AsyncMoteHTTPClient

async with AsyncMoteHTTPClient("http://127.0.0.1:4096", token) as api:
    session = await api.create_session("周报分析")
    upload = await api.upload(session["id"], "sales.csv", csv_bytes)
    result = await api.run(
        session["id"],
        f"分析 @{upload['path']} 并生成月结报告",
        on_event=lambda event: print(event["type"]),
        on_approval=lambda req: req["risk_level"] == "read",
    )
    artifacts = await api.artifacts(session["id"])
    content = await api.download(session["id"], artifacts[0]["id"])

    async with aclosing(api.stream_events(session["id"], str(cursor), reconnect=True)) as events:
        async for event in events:
            if event["type"] == "done":
                break
```

### 子进程嵌入（JSON-RPC）

`MoteSubprocessClient` 启动 `mote rpc`，通过双向 JSON-RPC 2.0 交互。构造函数传入默认 `on_approval` / `on_ask` 回调；`run_turn` 还可以按会话覆盖回调，并支持 `images`、`output_schema` 与 `on_event`。`call()` 可访问任意 JSON-RPC 方法；会话、模型、队列（含 `queue_update` / `queue.list` revision）、子代理、审计与诊断均有对应便捷方法。错误以 `MoteRPCError`（带 `rpc_code` 与 `data`）或 `MoteProcessError` 抛出。

```python
from mote_sdk import MoteSubprocessClient

with MoteSubprocessClient(
    binary="./bin/mote",
    extra_args=["--workspace", ".", "--no-mcp"],
    on_approval=lambda req: req["risk_level"] == "read",
) as agent:
    session = agent.create_session("Embedded Task")
    events = []
    result = agent.run_turn(
        session["id"],
        "检查仓库状态",
        on_event=events.append,
        on_ask=lambda req: "blue",
    )
    print(result["trace"]["stop_reason"], len(events))
```

### 网关客户端（云端多租户）

`MoteGatewayClient` 面向 `mote-gateway`：注册/登录自动保存 Bearer 令牌，管理租户与工作区、会话、审批代理、签名对象上传与下载。

```python
from mote_sdk import MoteGatewayClient

with MoteGatewayClient("http://127.0.0.1:8090") as gateway:
    auth = gateway.register("ada@example.com", "correct horse battery", name="Ada", tenant_name="Acme")
    workspace = gateway.create_workspace("tenant-id", "acme")
    session = gateway.create_session(workspace["id"], "Weekly report")

    uploaded = gateway.upload_signed(workspace["id"], session["id"], "sales.csv", csv_bytes)
    result = gateway.run(
        workspace["id"],
        session["id"],
        f"分析 @{uploaded['path']}",
        on_approval=lambda req: req["risk_level"] == "read",
    )
    artifacts = gateway.artifacts(workspace["id"], session["id"])
    data = gateway.download_artifact(workspace["id"], session["id"], artifacts[0]["id"])
```

`upload_signed()` 计算 SHA-256、预留签名直传 URL、PUT 字节并确认完成；签名 URL 不带 Bearer 令牌。`stream_events(workspace_id, session_id)` 透传 SSE 并支持 `Last-Event-ID`。

### 错误类型

| 异常 | 含义 |
|---|---|
| `MoteHTTPError` | 非 2xx 响应，继承 `urllib.error.HTTPError`（保留 `.code`）并携带 `.server_message`、`.error_code`、`.body`、`.request_id`、`.retry_after`。 |
| `MoteRPCError` | JSON-RPC 错误，携带 `.rpc_code` 与 `.data`。 |
| `MoteStreamError` | SSE 提前结束、数据非法或需要重新同步（`.resync_required`）。 |
| `MoteProcessError` | `mote rpc` 子进程退出、关闭或无法启动。 |
| `MoteTimeoutError` | 请求或等待轮次超时。 |

## TypeScript SDK

位于 [sdk/typescript](../sdk/typescript/README.md)，零运行时依赖，要求 Node.js 20+（或具备 WHATWG `fetch` 与 Web Streams 的运行时）。通用入口 `mote-sdk` 不依赖 Node API，可在浏览器、边缘运行时使用；子进程客户端位于子路径 `mote-sdk/rpc`。

```sh
npm install ./sdk/typescript
```

### HTTP + SSE

```ts
import { MoteClient } from "mote-sdk";

const client = new MoteClient({ baseUrl: "http://127.0.0.1:4096", token });
const session = await client.createSession({ title: "修复失败的测试" });

const result = await client.run(session.id, "修复失败的测试并运行 go test", {
  onEvent: (event) => console.log(event.type),
  onApproval: (request) => request.risk_level === "read",
  onAsk: () => "blue",
});
console.log(result.text, result.toolCalls, result.stopReason, result.trace);
```

`MoteClient` 覆盖 `prompt`、`waitForTurn`、`queue`/`updateQueueItem`/`withdraw`/`clearQueue`、`retry`/`followup`、`steer`/`cancel`、会话管理、变更/回退/导出、子代理与文件接口。`streamEvents()` 是异步生成器，传入 `lastEventId` 从游标续传，`reconnect: { attempts, baseDelayMs, maxDelayMs, onReconnect }` 启用自动重连。`run()` 在 `AbortSignal` 触发时默认调用 `cancel` 取消服务端轮次。

### 子进程 JSON-RPC

```ts
import { MoteRpcClient } from "mote-sdk/rpc";

const rpc = await MoteRpcClient.start({
  binary: "./bin/mote",
  args: ["--workspace", ".", "--no-mcp"],
  onApproval: (req) => req.risk_level === "read",
});
try {
  const session = await rpc.createSession("Embedded task");
  const { trace } = await rpc.runTurn(session.id, "检查仓库状态", {
    onEvent: (event) => console.log(event.type),
    onAsk: () => "blue",
  });
  console.log(trace.stop_reason);
} finally {
  await rpc.close();
}
```

`MoteRpcClient.start()` 等待子进程启动后返回；方法覆盖 `initialize`/`capabilities`、`modelsList`、会话/队列/子代理/审计/诊断与 `runTurn`。每次 `runTurn` 的回调按会话 ID 路由，可并发运行不同会话。错误类型：`MoteHTTPError`、`MoteRPCError`、`MoteStreamError`、`MoteProcessError`、`MoteTimeoutError`，均继承 `MoteError`。

### 网关客户端

```ts
import { MoteGatewayClient } from "mote-sdk";

const gateway = new MoteGatewayClient({ baseUrl: "http://127.0.0.1:8090" });
await gateway.register({ email, password, name: "Ada", tenantName: "Acme" });
const workspace = await gateway.createWorkspace(tenantId, { name: "acme" });
const session = await gateway.createSession(workspace.id, { title: "Weekly report" });

const record = await gateway.uploadSigned(workspace.id, session.id, "sales.csv", csvBytes);
const result = await gateway.run(workspace.id, session.id, `分析 @${record.path}`, {
  onApproval: (request) => request.risk_level === "read",
});
const artifacts = await gateway.artifacts(workspace.id, session.id);
const bytes = await gateway.downloadArtifact(workspace.id, session.id, artifacts[0].id);
```

`uploadSigned()` 使用 Web Crypto 计算摘要并完成 SHA-256 → 签名 PUT → 确认；`downloadUrl()` + `downloadSigned()` 处理短期签名下载。网关客户端同时暴露认证、租户成员、工作区配额/用量、会话代理、队列与审批/提问代理接口。

## 回归与契约测试

- Python：HTTP 同步/异步（[test_http.py](../sdk/python/tests/test_http.py)）、子进程 RPC 与类型化错误（[test_sdk.py](../sdk/python/tests/test_sdk.py)）、网关客户端（[test_gateway.py](../sdk/python/tests/test_gateway.py)）。
- TypeScript：HTTP/SSE（[http.test.ts](../sdk/typescript/test/http.test.ts)）、RPC（[rpc.test.ts](../sdk/typescript/test/rpc.test.ts)）、网关（[gateway.test.ts](../sdk/typescript/test/gateway.test.ts)）与 SSE 解析（[sse.test.ts](../sdk/typescript/test/sse.test.ts)）。
- Go：[pkg/mote/sdk_test.go](../pkg/mote/sdk_test.go)。

运行命令：

```sh
# Python（含异步需要 httpx）
go build -o bin/mote ./cmd/mote
MOTE_TEST_BIN="$PWD/bin/mote" PYTHONPATH=sdk/python python3 -m unittest discover -s sdk/python/tests
# TypeScript
cd sdk/typescript && npm install && npm test
```
