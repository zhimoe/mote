# Mote Python SDK

Python client for [Mote](../../README.md): local `mote serve`, `mote rpc`
subprocess embedding, and the multi-tenant `mote-gateway` control plane.
The SDK version is released in lockstep with Mote (currently `2.4.0`).

```sh
python -m pip install ./sdk/python
# optional async HTTP client (httpx)
python -m pip install './sdk/python[async]'
```

## Quick start (HTTP + SSE)

```python
from mote_sdk import MoteHTTPClient

client = MoteHTTPClient("http://127.0.0.1:4096", bearer_token=token)
session = client.create_session("修复失败的测试")

result = client.run(
    session["id"],
    "修复失败的测试并运行 go test",
    on_event=lambda event: print(event["type"]),
    on_approval=lambda request: request["risk_level"] == "read",
)
print(result.text, result.tool_calls, result.stop_reason)
```

`run()` captures the session cursor, streams SSE events, answers approvals and
structured questions through callbacks, and returns a `TurnResult` with text,
thinking, tool calls, usage, trace and stop reason. Without an `on_approval`
handler approvals are denied safely.

## Async

```python
from mote_sdk import AsyncMoteHTTPClient

async with AsyncMoteHTTPClient("http://127.0.0.1:4096", token) as api:
    session = await api.create_session("周报分析")
    upload = await api.upload(session["id"], "sales.csv", csv_bytes)
    result = await api.run(
        session["id"],
        f"分析 @{upload['path']}",
        on_approval=lambda request: request["risk_level"] == "read",
    )
```

Sync and async clients cover sessions, turns, queueing/editing/withdrawal/retry,
files and artifacts, subagents, diagnostics, models, audit, and reconnecting
`stream_events(..., last_event_id, reconnect=True)`. Events keep
`queue_update.promoted_id` and `turn_start.user_message_id` for promoting queued
items and deduplicating optimistic messages.

## Subprocess JSON-RPC

```python
from mote_sdk import MoteSubprocessClient

with MoteSubprocessClient(
    binary="./bin/mote",
    extra_args=["--workspace", ".", "--no-mcp"],
    on_approval=lambda request: request["risk_level"] == "read",
) as rpc:
    session = rpc.create_session("Embedded task")
    events = []
    result = rpc.run_turn(session["id"], "检查仓库状态", on_event=events.append)
    print(result["trace"]["stop_reason"], events)
```

Per-turn `on_approval` / `on_ask` callbacks override the defaults.

## Multi-tenant gateway

```python
from mote_sdk import MoteGatewayClient

with MoteGatewayClient("http://127.0.0.1:8090") as gateway:
    gateway.register("ada@example.com", "correct horse battery", name="Ada", tenant_name="Acme")
    workspace = gateway.create_workspace("tenant-id", "acme")
    session = gateway.create_session(workspace["id"], "Weekly report")
    uploaded = gateway.upload_signed(workspace["id"], session["id"], "sales.csv", csv_bytes)
    result = gateway.run(workspace["id"], session["id"], f"分析 @{uploaded['path']}")
```

## Errors

`MoteHTTPError` (subclass of `urllib.error.HTTPError` with `server_message`,
`error_code`, `body`, `request_id`), `MoteRPCError` (`rpc_code`, `data`),
`MoteStreamError`, `MoteProcessError` and `MoteTimeoutError` all extend
`MoteError`.

## Tests

```sh
go build -o bin/mote ./cmd/mote
MOTE_TEST_BIN="$PWD/bin/mote" PYTHONPATH=sdk/python python3 -m unittest discover -s sdk/python/tests -v
```
