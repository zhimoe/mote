<div align="center">
  <a href="https://mote.zhi.moe">
    <img src="assets/logo.svg" width="84" height="84" alt="Mote Logo">
  </a>
  <h1>Mote</h1>
  <p>
    <strong>Single-binary Go agent runtime for terminal coding and hosted web/cloud applications.</strong>
  </p>
  <p>
    <a href="https://mote.zhi.moe"><strong>mote.zhi.moe</strong></a>
    &nbsp;·&nbsp;
    <a href="#quick-start">Quick Start</a>
    &nbsp;·&nbsp;
    <a href="docs/architecture.md">Architecture</a>
    &nbsp;·&nbsp;
    <a href="docs/web-api.md">API &amp; SDKs</a>
    &nbsp;·&nbsp;
    <a href="AGENTS.md">Agent Guide</a>
  </p>
</div>

---

[Mote 2.5.0](https://github.com/zhimoe/mote/releases/tag/v2.5.0) adds project-isolated & personal memory, `/btw` zero-context side questions, lossless `/undo` & `/redo`, `/plan edit` in `$EDITOR`, declarative `.mote/hooks.json` lifecycle hooks, warm incremental LSP diagnostics, full-access `--yolo` (`--dangerously-skip-permissions`), ACP v1 session loading and history replay, and MCP resources and prompt templates. Python and TypeScript SDKs share this version.

Mote runs your terminal TUI, headless scripts, editor integrations (ACP), subprocess JSON-RPC, embedded Web Terminal, and hosted HTTP/SSE/WS workers on one shared Go engine, tool registry, approval policy, and SQLite session store.

## Highlights

- **One kernel, every surface**: interactive TUI (`mote`), headless scripts (`mote -p`), HTTP/SSE/WS server (`mote serve`), bidirectional JSON-RPC (`mote rpc`), ACP (`mote acp`), and official Go / Python / TypeScript SDKs.
- **Built for long-horizon coding**: `/goal` autonomous outer loop with verification gates and compaction-proof Goal Ledger, 3-level progressive 413 context recovery, truncated tool-arg self-healing, semantic loop guard, and `FileStateCache` read-before-edit checks.
- **Defense-in-depth security**: OS sandboxing on macOS (Seatbelt) and Linux (`bwrap` + `prlimit`), `.git` & credential protection with taint-aware approvals in `auto` mode, unrestricted host access via `--yolo` / `--dangerously-skip-permissions`, origin-scoped `web_fetch` grants, and file snapshots with hunk-level `/changes`, `/undo`, `/redo`, & `/rewind`.
- **Rich built-in runtime**: persistent Chrome automation (`agent-browser` + interactive `handoff`), managed Python/Node document environment (`pdf`/`docx`/`xlsx`/`pptx`), project-isolated & cross-session personal memory, MoeJS JS/TS plugins & `codemode`, and remote MCP with OAuth 2.1.

## Quick Start

Requires Go 1.27+. Supports DeepSeek, OpenAI, Anthropic, and OpenAI-compatible endpoints.

```sh
go build -o bin/mote ./cmd/mote
./bin/mote login
./bin/mote doctor
./bin/mote
```

### Everyday Workflows

```sh
# Interactive TUI (use /help, /btw, /undo, /redo, /plan, /changes, /rewind, /resume)
./bin/mote
./bin/mote "Summarize @README.md"
./bin/mote --yolo   # or --dangerously-skip-permissions for unrestricted host access

# Long-horizon autonomous goal inside TUI
# /goal --verify "go test ./..." Refactor auth middleware

# Headless scripting (text, json, stream-json, --output-schema)
./bin/mote -p "List the main packages" --output-format json

# Hosted API & embedded Web Terminal (http://127.0.0.1:4096)
./bin/mote serve --port 4096
```

## Entry Points

| Surface | Command / Package | Use Case |
|---|---|---|
| Interactive TUI | `./bin/mote` | Daily coding, diffs, `/plan`, `/goal`, background tasks & worktree subagents |
| Headless CLI | `./bin/mote -p "..."` | CI jobs, automation scripts, structured JSON Schema outputs |
| Hosted API & Web UI | `./bin/mote serve` (`cmd/mote-server`) | Single-workspace HTTP/SSE/WS server, file uploads/artifacts, Web Terminal |
| Subprocess & Editor | `./bin/mote rpc` · `./bin/mote acp` | Embedded JSON-RPC 2.0 agents and editor ACP integration |
| External SDKs & Cloud | `pkg/mote` · [Python](sdk/python/README.md) · [TypeScript](sdk/typescript/README.md) · `cmd/mote-gateway` | Integrating Mote into apps or multi-tenant cloud platforms |

> **Security boundaries**: One `mote serve` instance serves **one trusted workspace** (multi-tenancy belongs in `cmd/mote-gateway` or an external control plane). Windows has no native OS sandbox (explicit non-goal; use WSL2 or a container when OS isolation is required).

## Documentation

| Document | Scope |
|---|---|
| [AGENTS.md](AGENTS.md) | Engineering guide for AI agents & contributors: commands, layering rules, non-goals |
| [docs/pitfalls.md](docs/pitfalls.md) | Hard-won pitfalls and security/sandbox/LLM/SQLite/gateway/TUI invariants |
| [docs/architecture.md](docs/architecture.md) | Module layers, dependency rules, event envelope contract |
| [docs/web-api.md](docs/web-api.md) | External integration contract (`mote serve`, HTTP/SSE/WS, files, probes, RPC/ACP, SDKs, `mote-gateway`) |
| [docs/tui-activity-spec.md](docs/tui-activity-spec.md) | TUI thinking/tool grouping, glyph width rules, two-level click roll-up |
| [docs/goal-and-recovery-spec.md](docs/goal-and-recovery-spec.md) | `/goal` autonomous loop, Goal Ledger, 3-level 413 recovery, semantic loop guard |
| [config.example.json](config.example.json) | Complete configuration schema & defaults |

## Verification & Releases

```sh
./scripts/check-fast.sh
go test -race ./...
```

Cut a release with `./scripts/release.sh X.Y.Z` (syncs Go/Python/TS versions, runs test suites, builds macOS arm64 / Linux amd64 / Windows amd64 binaries with `SHA256SUMS`, tags, and publishes the GitHub release).

---

<p align="center">
  <a href="https://mote.zhi.moe">mote.zhi.moe</a>
</p>

### Coding tools and automation

See [Agent configuration](docs/agent-tools.md) for language servers, workspace checks, model adapters, and optional shell snapshots. Run `mote --goal --verify auto "Fix the failing tests"` for a bounded verification loop. Hosted clients can [start goals and schedule prompts](docs/web-api.md#自主目标与定时任务).
