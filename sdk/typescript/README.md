# Mote TypeScript SDK

Official TypeScript/JavaScript SDK for [Mote](../../README.md): the coding agent
and cloud agent runtime. Zero runtime dependencies — it uses the built-in
`fetch`, Web Streams, and Node's `child_process` (for the RPC transport).
The SDK version is released in lockstep with Mote.

```sh
npm install ./sdk/typescript
```

Requires Node.js 20+ (or any runtime with WHATWG `fetch` + `ReadableStream`).
The universal entry (`mote-sdk`) works in Node, browsers, Bun, Deno, and edge
workers; the subprocess transport lives in `mote-sdk/rpc` (Node.js only).

## Quick start: local `mote serve` over HTTP + SSE

```ts
import { MoteClient } from "mote-sdk";

const client = new MoteClient({ baseUrl: "http://127.0.0.1:4096", token: process.env.MOTE_TOKEN });
const session = await client.createSession({ title: "Fix failing tests" });

const result = await client.run(session.id, "Fix the failing test and run go test", {
  onEvent: (event) => console.log(event.type, event.payload),
  // Return true/false or an ApprovalDecision. Without a handler, approvals are denied.
  onApproval: (request) => request.risk_level === "read",
  onAsk: (request) => "blue",
});

console.log(result.text);        // streamed assistant text
console.log(result.toolCalls);   // merged tool_call_start / tool_call_result records
console.log(result.stopReason);
console.log(result.trace);       // persisted TurnTrace when available
```

`run()` captures the session cursor before submitting the prompt, consumes SSE
with automatic `Last-Event-ID` reconnects, answers approvals/asks through the
same transport, and resolves with text, thinking, tool calls, usage, and trace.

### Manual control

```ts
const accepted = await client.prompt(session.id, "write the report", {
  wait: false,
  queueMode: "enqueue",
  idempotencyKey: "report-2026-12-16",
});
await client.waitForTurn(session.id, accepted.trace.turn_id);

// Resume SSE from a sequence cursor; reconnect with backoff when the stream drops.
for await (const event of client.streamEvents(session.id, {
  lastEventId: 0,
  reconnect: { attempts: 5, baseDelayMs: 250, maxDelayMs: 5000 },
})) {
  if (event.type === "done") break;
}

for await (const event of client.streamEvents(session.id, { lastEventId: 0 })) {
  if (event.type === "approval_required") {
    await client.approve(event.payload.approval_id, { approved: true, always_allow: false });
  }
  if (event.type === "ask_required") {
    await client.answer(event.payload.ask_id, "blue");
  }
}
```

The client covers the core `mote serve` session, runtime, file, goal, and
schedule endpoints: `capabilities`, `models`, `doctor`, `audit`, `reload`,
`switchModel`/`setMode`/`setEffort`, session CRUD & `searchSessions`,
messages/traces/state/usage, queue inspect/edit/withdraw/clear (`updateQueueItem`),
`retry`, `followup`, `steer`/`cancel`, changes/diff/rewind preview/fork/compact/export,
subagents, autonomous goals (`startGoal`/`goalStatus`/`stopGoal`), schedules,
and uploads/artifacts/downloads (`run()` handles interactions for you).
Events keep `queue_update.promoted_id` and `turn_start.user_message_id` for
promoting queued items and deduplicating optimistic messages.

## Subprocess embedding: `mote rpc`

```ts
import { MoteRpcClient } from "mote-sdk/rpc";

const rpc = await MoteRpcClient.start({
  binary: "./bin/mote",
  args: ["--workspace", process.cwd(), "--no-mcp"],
  onApproval: (req) => req.risk_level === "read",
  onAsk: (req) => "blue",
});

try {
  const caps = await rpc.initialize();
  const session = await rpc.createSession("Embedded task");
  const events: string[] = [];
  const { trace } = await rpc.runTurn(session.id, "Check repo status", {
    onEvent: (event) => events.push(event.type),
  });
  console.log(trace.stop_reason, events);
} finally {
  await rpc.close();
}
```

Per-turn `onApproval` / `onAsk` / `onEvent` callbacks override the defaults and
are routed by session ID, so turns on different sessions can run concurrently.
Errors surface as `MoteRPCError` (with `rpcCode` and `data`), `MoteProcessError`
when the child exits, and `MoteTimeoutError` when `timeoutMs` elapses.

## Cloud runtime: `mote-gateway`

```ts
import { MoteGatewayClient } from "mote-sdk";

const gateway = new MoteGatewayClient({ baseUrl: "http://127.0.0.1:8090" });
await gateway.register({
  email: "ada@example.com",
  password: "correct horse battery",
  name: "Ada",
  tenantName: "Acme",
}); // stores the Bearer token on the client

const workspace = await gateway.createWorkspace("tenant-id", { name: "acme" });
const session = await gateway.createSession(workspace.id, { title: "Weekly report" });

const record = await gateway.uploadSigned(workspace.id, session.id, "sales.csv", csvBytes);
const result = await gateway.run(workspace.id, session.id, `Analyze @${record.path}`, {
  onApproval: (req) => req.risk_level === "read",
  onEvent: (event) => console.log(event.type),
});

const artifacts = await gateway.artifacts(workspace.id, session.id);
const bytes = await gateway.downloadArtifact(workspace.id, session.id, artifacts[0].id);
```

`streamEvents(workspaceId, sessionId)` proxies SSE with `Last-Event-ID`, and
`uploadSigned()` performs the three-step signed object upload (SHA-256 hash →
signed PUT → complete). Signed upload/download URLs never include the Bearer
token.

## Errors

| Class | Meaning |
|---|---|
| `MoteHTTPError` | Non-2xx HTTP response. Carries `status`, `serverMessage`, `code`, `body`, `requestId`, and `retryAfter`. |
| `MoteRPCError` | JSON-RPC error from `mote rpc`. Carries `rpcCode` and `data`. |
| `MoteStreamError` | SSE stream ended early, returned invalid data, or required a resync (`resyncRequired`). |
| `MoteProcessError` | The `mote rpc` child process exited or failed to start. |
| `MoteTimeoutError` | A request or `waitForTurn` exceeded its timeout. |

All extend `MoteError`. Every request accepts an `AbortSignal`; aborting `run()`
cancels the active turn on the server by default (`cancelOnAbort: false` to
disable). Approval/ask handler exceptions deny/cancel safely instead of leaving
the server waiting.

## Development

```sh
cd sdk/typescript
npm install
go build -o ../../bin/mote ../../cmd/mote
npm test        # builds src + tests and runs node --test
npm run typecheck
```

Tests cover SSE parsing, streaming `run()` with approval/deny/question
callbacks, queueing and `waitForTurn`, file/artifact persistence across restart,
reconnect with `Last-Event-ID`, RPC lifecycle/errors/timeouts, and the gateway
client including signed uploads.
