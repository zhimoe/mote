# Mote Agent Engineering Guide

This repository is the Mote Go agent runtime (`cmd/mote`, `cmd/mote-server`, `cmd/mote-gateway`, `pkg/mote`, `sdk/python`, `sdk/typescript`).

Read [docs/pitfalls.md](docs/pitfalls.md) before changing security, sandbox, taint, engine recovery, SQLite storage, browser, TUI rendering, or gateway code.

## Commands

```sh
# Build & test
go build ./...
go vet ./...
go test ./...
go test -race ./...

# Fast CI gate (gofmt, architecture deps, protocol docs, ref checks, Python & TS SDK checks)
./scripts/check-fast.sh

# Native OS sandbox verification (macOS Seatbelt / Linux bwrap)
MOTE_REQUIRE_NATIVE=1 go test -count=1 -v ./internal/sandbox

# SDK tests
go build -o bin/mote ./cmd/mote
MOTE_TEST_BIN="$PWD/bin/mote" PYTHONPATH=sdk/python python3 -m unittest discover -s sdk/python/tests
(cd sdk/typescript && MOTE_TEST_BIN="$PWD/../../bin/mote" npm test)
```

## Architecture & Dependency Rules

Package dependencies flow strictly downward and are enforced by [dependencies_test.go](internal/architecture/dependencies_test.go) on every `go test ./...`. Never bypass a boundary. Review every new import against that table and [transitive and API boundaries](internal/architecture/layers_test.go). Remove unused permissions.

- `internal/protocol`, `internal/config`, `internal/runtimeenv`, `internal/diff`, `internal/proc`, `internal/clipboard` are leaf packages.
- `internal/llm` depends only on `config` and `protocol`.
- `internal/core/engine` must not import `core/runtime`, concrete tool subpackages, transports, or `cli`.
- `internal/core/runtime` assembles engine/tools/MCP/plugins/skills/memory/runtimeenv; it must not import transports, `cli`, `cmd`, or `platform`.
- `internal/tools/*` must not import `internal/core`, `internal/transport`, `internal/cli`, `internal/mcp`, `internal/plugins`, `platform`, `pkg`, or `cmd`.
- Transports (`tui`, `headless`, `acp`, `rpc`, `httpapi`) are siblings and must not import each other or `internal/cli`. Transports, CLI, and `pkg/mote` must use Runtime for engine operations and turn types; keep `Runtime.engine` unexported and avoid concrete storage implementations there.
- `platform/gateway` is isolated from kernel internals; it may only share `internal/protocol`.

## Core Invariants & Explicit Non-Goals

- **Single trusted workspace per `mote serve`**: sessions on one instance share workspace files, SQLite, and credentials. Multi-tenancy belongs exclusively in `platform/gateway` (`cmd/mote-gateway`) or an external control plane (e.g. `mote-cloud`).
- **No Windows native OS sandbox (explicit non-goal)**: native Windows uses app-layer policy + approvals (`backend=none`) and rejects `no_network=true`. Do not schedule or implement AppContainer/WFP sandboxing.
- **No permission mode aliases**: canonical modes are `auto` (default), `yolo`, and read-only `plan` (`/plan`, `/review`). Reject old aliases (`auto-edit`, `read-only`, `full-auto`).
- **Strict config decoding**: `config.json` and `.mote/config.json` reject unknown fields (`json.RejectUnknownMembers(true)`). Keep [config.example.json](config.example.json) aligned with `config.Default()`.
- **Test-coupled docs**:
  - `internal/protocol/docs_test.go` parses the JSON event example in [docs/architecture.md](docs/architecture.md).
  - `internal/transport/httpapi/docs_test.go` extracts every `METHOD /api/v1/...` route in [docs/web-api.md](docs/web-api.md) and asserts it exists and requires auth.
  - `scripts/verify-refs.py` validates any `path:line` reference in Markdown docs — prefer file/symbol links over brittle line numbers.

## Documentation Map

| Doc | Scope |
|---|---|
| [docs/pitfalls.md](docs/pitfalls.md) | Hard-won bugs, security/sandbox boundaries, LLM/SQLite/gateway/TUI invariants |
| [docs/architecture.md](docs/architecture.md) | Layering, dependency rules, event envelope contract |
| [docs/web-api.md](docs/web-api.md) | External integration contract (`mote serve` HTTP/SSE/WS, files, probes, RPC/ACP, SDKs, `mote-gateway`) |
| [docs/agent-tools.md](docs/agent-tools.md) | Built-in coding/LSP/symbols, web, browser, OpenAPI, workflow, and automation tool reference |
| [docs/tui-activity-spec.md](docs/tui-activity-spec.md) | TUI thinking/tool grouping, glyph width rules, two-level click roll-up (shared with Ris) |
| [docs/goal-and-recovery-spec.md](docs/goal-and-recovery-spec.md) | `/goal` autonomous outer loop, Goal Ledger, 3-level 413 recovery, semantic loop guard |
