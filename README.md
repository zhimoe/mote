# Mote

Mote is a Go agent runtime for terminal coding and web applications. Use it to edit a repository, review a delegated change, or analyze files in a browser. The terminal, server, editor integrations and SDKs share the same tools, approval rules and session engine.

[Documentation · 中文文档](docs/README.md) · [Configuration](docs/configuration.md) · [HTTP API](docs/web-api.md) · [Roadmap](docs/runtime-roadmap.md)

## Quick start

Build from the repository root with Go 1.27 or later. Mote supports DeepSeek, OpenAI, Anthropic and OpenAI-compatible endpoints.

```sh
go build -o bin/mote ./cmd/mote
./bin/mote login
./bin/mote doctor
./bin/mote
```

The current directory becomes the workspace. For a first task, enter `Summarize @README.md`. Use `/plan <task>` for a read-only plan, `/plan approve` to start work, `/goal --verify "go test ./..." <goal>` for autonomous multi-cycle refactoring with a verification gate, and `/changes` to inspect edits. Use `/resume` to reopen a session.

On TUI, headless and `serve` startup Mote prepares a shared Python/Node runtime environment under the data directory (`runtime/`, preinstalled with PDF, Office, data and plotting libraries) and materializes the built-in `pdf`, `docx`, `xlsx` and `pptx` skills. Bundled helpers such as `rg` and `fd` are picked up from `MOTE_TOOLS_DIR`. Set `MOTE_DISABLE_RUNTIME_ENV=1` to skip provisioning; see [configuration](docs/configuration.md#运行参数) for paths, verification and sandbox mounts.

Shell, Git, browser and stdio MCP commands use an OS sandbox on macOS (Seatbelt) and Linux (bubblewrap and prlimit). Windows has no native OS sandbox and none is planned; native Windows relies on the application policy and approvals, and `no_network=true` is rejected. Use WSL2 or a container when OS-level isolation is required. Check [sandbox requirements](docs/configuration.md#执行环境与验收) before enabling tools.

## Choose an entry point

| Task | Start here |
|---|---|
| Work interactively | [TUI commands](docs/tui-commands.md) cover attachments, approvals, interactive terminals, rewind, `/goal`, activity roll-up and the bottom status line. |
| Run long-horizon autonomous goals | [Goal & recovery spec](docs/goal-and-recovery-spec.md) covers `/goal` verification gates, compaction-proof goal ledgers and progressive context recovery. |
| Automate a task | [CLI guide](docs/cli.md) covers text, JSON, JSONL, schema validation and `mote browser` profile commands. |
| Process PDF, Office or data files | [Built-in document skills and shared runtime](docs/configuration.md#运行参数) cover PDF, DOCX, XLSX, PPTX, Python/Node environments and bundled `rg`/`fd`. |
| Delegate a change | [Subagents](docs/agents.md) explains worktrees, budgets and explicit merges. |
| Connect an editor | Run `./bin/mote acp` for ACP or `./bin/mote rpc` for JSON-RPC over stdio. |
| Embed Mote | Use the [Go, Python and TypeScript SDKs](docs/sdk.md) or the [HTTP API](docs/web-api.md) with SSE or WebSocket. |
| Add tools | Write a [JS/TS plugin](docs/plugins.md), use [Codemode](docs/codemode.md), or connect an [MCP server](examples/office/analysis.md). |

## Run a script

```sh
./bin/mote -p "Summarize @README.md" --output-format json
./bin/mote -p "List the main packages" --output-format stream-json
```

One-shot commands support synchronous delegation. In the TUI, writable background agents start from committed `HEAD` in a detached worktree at a Git root. Review with `/agents diff <id>` before merging. Shell and external tool effects are outside file rewind coverage.

## Start Web Terminal

```sh
./bin/mote serve --port 4096
```

Open [localhost](http://127.0.0.1:4096). To build the standalone server, run `go build -o bin/mote-server ./cmd/mote-server`.

**Use one instance per trusted workspace.** Sessions share files and credentials. A service token grants access to all sessions on that instance. Keep secrets outside the workspace. For uploads and downloads, configure a fixed `MOTE_SERVE_TOKEN` and start with `--files`. See the [file API](docs/web-api.md#文件与月结报告) and [CSV, XLSX and PDF example](examples/office/analysis.md). For multiple tenants, put the independent [gateway](docs/gateway.md) in front of per-workspace workers; do not share one `mote serve` instance across untrusted users.

## Development

Review the [architecture](docs/architecture.md) and [configuration example](config.example.json). Cross-agent evaluation (mote / niya / pi) lives in the separate `agent-eval` repository. Run `go test ./...` for the Go suite and `./scripts/check-fast.sh` for format, dependency, protocol, documentation and SDK checks. The [documentation index](docs/README.md) links to verification steps, planned work and historical results. Cut a release with `./scripts/release.sh X.Y.Z`; it bumps the shared version, runs tests, builds macOS arm64, Linux amd64 and Windows amd64 binaries, pushes the tag and publishes the GitHub release.
