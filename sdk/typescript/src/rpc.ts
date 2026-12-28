// Spawns `mote rpc` and speaks bidirectional JSON-RPC 2.0 over stdio.
// Import from `mote-sdk/rpc` (Node.js only).

import { spawn, type ChildProcessWithoutNullStreams } from "node:child_process";
import { MoteProcessError, MoteRPCError, MoteTimeoutError } from "./errors.js";
import { resolveApproval, resolveAsk } from "./runner.js";
import type {
  AgentReport,
  ApprovalHandler,
  ApprovalRequest,
  AskHandler,
  AskRequest,
  AuditEvent,
  Capabilities,
  DoctorReport,
  EventHandler,
  FileSnapshot,
  ImageAttachment,
  JsonObject,
  MCPServerStatus,
  MessageHistory,
  ModelsReport,
  MoteEvent,
  PluginInfo,
  PromptResponse,
  QueueState,
  RewindPreview,
  RiskLevel,
  Session,
  SessionDiff,
  SessionState,
  SkillInfo,
} from "./types.js";

export interface MoteRpcClientOptions {
  /** Path to the `mote` binary. Defaults to `MOTE_BIN` or `mote` on PATH. */
  binary?: string;
  /** Extra arguments passed after `rpc` (e.g. `["--workspace", "/repo", "--no-mcp"]`). */
  args?: string[];
  cwd?: string;
  env?: Record<string, string | undefined>;
  /** Default approval callback when a turn has none. */
  onApproval?: ApprovalHandler;
  /** Default structured-question callback when a turn has none. */
  onAsk?: AskHandler;
  /** Default event listener for every turn. */
  onEvent?: EventHandler;
  /** Default request timeout in milliseconds. Default 0 (no timeout; turns can run for minutes). */
  timeoutMs?: number;
  /** Optional stderr observer; stderr is captured but never printed by default. */
  onStderr?: (chunk: string) => void;
}

export interface RpcCallOptions {
  timeoutMs?: number;
  signal?: AbortSignal;
}

export interface RpcTurnOptions {
  onEvent?: EventHandler;
  onApproval?: ApprovalHandler;
  onAsk?: AskHandler;
  outputSchema?: JsonObject | string;
  images?: ImageAttachment[];
  timeoutMs?: number;
  signal?: AbortSignal;
}

interface PendingCall {
  resolve: (value: unknown) => void;
  reject: (error: Error) => void;
}

interface TurnContext {
  onEvent?: EventHandler;
  onApproval?: ApprovalHandler;
  onAsk?: AskHandler;
}

interface RpcMessage {
  jsonrpc?: string;
  id?: string | number | null;
  method?: string;
  params?: Record<string, unknown>;
  result?: unknown;
  error?: { code?: number; message?: string; data?: unknown };
}

function abortError(): Error {
  return new DOMException("The operation was aborted.", "AbortError");
}

const STDERR_LIMIT = 8 * 1024;

export class MoteRpcClient {
  private readonly child: ChildProcessWithoutNullStreams;
  private readonly pending = new Map<string, PendingCall>();
  private readonly turnContexts = new Map<string, TurnContext>();
  private readonly defaults: TurnContext;
  private readonly defaultTimeoutMs: number;
  private readonly onStderr: MoteRpcClientOptions["onStderr"];
  private buffer = "";
  private stderrTail = "";
  private nextId = 0;
  private closed = false;
  private closePromise?: Promise<void>;

  private constructor(child: ChildProcessWithoutNullStreams, options: MoteRpcClientOptions) {
    this.child = child;
    this.defaultTimeoutMs = options.timeoutMs ?? 0;
    this.defaults = {
      ...(options.onApproval !== undefined ? { onApproval: options.onApproval } : {}),
      ...(options.onAsk !== undefined ? { onAsk: options.onAsk } : {}),
      ...(options.onEvent !== undefined ? { onEvent: options.onEvent } : {}),
    };
    this.onStderr = options.onStderr;

    child.stdout.setEncoding("utf8");
    child.stdout.on("data", (chunk: string) => {
      this.buffer += chunk;
      let newline = this.buffer.indexOf("\n");
      while (newline !== -1) {
        const line = this.buffer.slice(0, newline).replace(/\r$/, "");
        this.buffer = this.buffer.slice(newline + 1);
        if (line.trim()) this.handleLine(line);
        newline = this.buffer.indexOf("\n");
      }
    });
    child.stderr.setEncoding("utf8");
    child.stderr.on("data", (chunk: string) => {
      this.stderrTail = (this.stderrTail + chunk).slice(-STDERR_LIMIT);
      this.onStderr?.(chunk);
    });
    child.stdin.on("error", () => {
      // EPIPE after the child exits is expected; pending calls are rejected by
      // the close handler with the exit status.
    });
    child.on("error", (error: Error) => {
      this.closed = true;
      this.rejectAll(new MoteProcessError(`mote rpc process error: ${error.message}`, { cause: error }));
    });
    child.on("close", (code, signal) => {
      this.closed = true;
      if (this.buffer.trim()) {
        const line = this.buffer.trim();
        this.buffer = "";
        this.handleLine(line);
      }
      const tail = this.stderrTail.trim();
      this.rejectAll(
        new MoteProcessError(
          `mote rpc process exited (code=${code ?? "null"}, signal=${signal ?? "null"})${tail ? `: ${tail}` : ""}`,
          { exitCode: code, signal },
        ),
      );
    });
  }

  /** Spawn `mote rpc` and resolve once the child process is running. */
  static async start(options: MoteRpcClientOptions = {}): Promise<MoteRpcClient> {
    const binary = options.binary ?? process.env.MOTE_BIN ?? "mote";
    const args = ["rpc", ...(options.args ?? [])];
    const child = spawn(binary, args, {
      ...(options.cwd !== undefined ? { cwd: options.cwd } : {}),
      env: options.env ?? process.env,
      stdio: ["pipe", "pipe", "pipe"],
    });
    await new Promise<void>((resolve, reject) => {
      const onSpawn = () => {
        cleanup();
        resolve();
      };
      const onError = (error: Error) => {
        cleanup();
        reject(new MoteProcessError(`failed to start ${binary} rpc: ${error.message}`, { cause: error }));
      };
      const cleanup = () => {
        child.off("spawn", onSpawn);
        child.off("error", onError);
      };
      child.once("spawn", onSpawn);
      child.once("error", onError);
    });
    return new MoteRpcClient(child, options);
  }

  /** True once the child process has exited or close() was called. */
  get isClosed(): boolean {
    return this.closed;
  }

  // -------------------------------------------------------------------------
  // Wire handling
  // -------------------------------------------------------------------------

  private write(message: unknown): Promise<void> {
    if (this.closed || !this.child.stdin.writable) {
      return Promise.reject(new MoteProcessError("mote rpc stdin is closed"));
    }
    const line = `${JSON.stringify(message)}\n`;
    return new Promise<void>((resolve, reject) => {
      try {
        this.child.stdin.write(line, (error) => {
          if (error) reject(new MoteProcessError(`write to mote rpc failed: ${error.message}`, { cause: error }));
          else resolve();
        });
      } catch (error) {
        reject(
          new MoteProcessError(`write to mote rpc failed: ${error instanceof Error ? error.message : String(error)}`, {
            cause: error,
          }),
        );
      }
    });
  }

  private rejectAll(error: Error): void {
    for (const [, pending] of this.pending) pending.reject(error);
    this.pending.clear();
  }

  private handleLine(line: string): void {
    let message: RpcMessage;
    try {
      message = JSON.parse(line) as RpcMessage;
    } catch {
      return; // ignore non-JSON noise
    }
    if (typeof message.method === "string") {
      if (message.method === "event") {
        const event = message.params?.event as MoteEvent | undefined;
        if (event) this.dispatchEvent(event);
        return;
      }
      if (
        (message.method === "approval.request" || message.method === "ask.request") &&
        message.id !== undefined &&
        message.id !== null
      ) {
        void this.handleServerCallback(message);
        return;
      }
    }
    if (message.id !== undefined && message.id !== null) {
      const key = String(message.id);
      const pending = this.pending.get(key);
      if (!pending) return;
      this.pending.delete(key);
      if (message.error) {
        pending.reject(
          new MoteRPCError(message.error.code ?? -32000, message.error.message ?? "rpc error", message.error.data),
        );
      } else {
        pending.resolve(message.result);
      }
    }
  }

  private dispatchEvent(event: MoteEvent): void {
    const context = this.turnContexts.get(event.session_id) ?? this.turnContexts.get("");
    const handler = context?.onEvent ?? this.defaults.onEvent;
    if (!handler) return;
    try {
      const result = handler(event);
      if (result && typeof (result as Promise<void>).catch === "function") {
        (result as Promise<void>).catch(() => {});
      }
    } catch {
      // A listener failure must not break the JSON-RPC reader loop.
    }
  }

  private async handleServerCallback(message: RpcMessage): Promise<void> {
    const params = message.params ?? {};
    const sessionId = typeof params.session_id === "string" ? params.session_id : "";
    const context = this.turnContexts.get(sessionId) ?? this.turnContexts.get("");
    if (message.method === "approval.request") {
      const request: ApprovalRequest = {
        approval_id: String(params.approval_id ?? ""),
        ...(typeof params.session_id === "string" ? { session_id: params.session_id } : {}),
        ...(typeof params.turn_id === "string" ? { turn_id: params.turn_id } : {}),
        tool_name: String(params.tool_name ?? ""),
        risk_level: (params.risk_level ?? "exec") as RiskLevel,
        summary: String(params.summary ?? ""),
        ...(typeof params.diff === "string" ? { diff: params.diff } : {}),
        ...(params.args && typeof params.args === "object" ? { args: params.args as JsonObject } : {}),
      };
      const decision = await resolveApproval(context?.onApproval ?? this.defaults.onApproval, request);
      await this.write({
        jsonrpc: "2.0",
        id: message.id,
        result: {
          approved: decision.approved,
          always_allow: decision.always_allow ?? false,
          reason: decision.reason ?? "",
        },
      }).catch(() => {});
      return;
    }
    if (message.method === "ask.request") {
      const request: AskRequest = {
        ask_id: String(params.ask_id ?? ""),
        ...(typeof params.session_id === "string" ? { session_id: params.session_id } : {}),
        ...(typeof params.turn_id === "string" ? { turn_id: params.turn_id } : {}),
        ...(typeof params.question === "string" ? { question: params.question } : {}),
        ...(Array.isArray(params.options) ? { options: params.options } : {}),
        multiple: Boolean(params.multiple),
        allow_other: Boolean(params.allow_other),
        ...(Array.isArray(params.questions) ? { questions: params.questions } : {}),
      };
      const response = await resolveAsk(context?.onAsk ?? this.defaults.onAsk, request);
      await this.write({
        jsonrpc: "2.0",
        id: message.id,
        result: {
          answer: response.answer ?? "",
          answers: response.answers,
          cancelled: response.cancelled ?? false,
        },
      }).catch(() => {});
    }
  }

  // -------------------------------------------------------------------------
  // Request API
  // -------------------------------------------------------------------------

  call<T>(method: string, params: JsonObject = {}, options: RpcCallOptions = {}): Promise<T> {
    if (this.closed) {
      return Promise.reject(new MoteProcessError("mote rpc client is closed"));
    }
    const id = `ts-${++this.nextId}`;
    return new Promise<T>((resolve, reject) => {
      let timer: ReturnType<typeof setTimeout> | undefined;
      const onAbort = () => {
        if (this.pending.delete(id)) {
          cleanup();
          reject((options.signal?.reason as Error | undefined) ?? abortError());
        }
      };
      const cleanup = () => {
        if (timer !== undefined) clearTimeout(timer);
        options.signal?.removeEventListener("abort", onAbort);
      };
      if (options.signal) {
        if (options.signal.aborted) {
          reject((options.signal.reason as Error | undefined) ?? abortError());
          return;
        }
        options.signal.addEventListener("abort", onAbort, { once: true });
      }
      this.pending.set(id, {
        resolve: (value) => {
          cleanup();
          resolve(value as T);
        },
        reject: (error) => {
          cleanup();
          reject(error);
        },
      });
      const timeoutMs = options.timeoutMs ?? this.defaultTimeoutMs;
      if (timeoutMs > 0) {
        timer = setTimeout(() => {
          if (this.pending.delete(id)) {
            cleanup();
            reject(new MoteTimeoutError(`mote rpc method ${method} timed out after ${timeoutMs}ms`));
          }
        }, timeoutMs);
      }
      this.write({ jsonrpc: "2.0", id, method, params }).catch((error: Error) => {
        if (this.pending.delete(id)) {
          cleanup();
          reject(error);
        }
      });
    });
  }

  // -------------------------------------------------------------------------
  // Host and model catalog
  // -------------------------------------------------------------------------

  initialize(): Promise<Capabilities> {
    return this.call<Capabilities>("initialize");
  }

  capabilities(): Promise<Capabilities> {
    return this.call<Capabilities>("capabilities");
  }

  modelsList(sessionId = ""): Promise<ModelsReport> {
    return this.call<ModelsReport>("models.list", { session_id: sessionId });
  }

  doctor(): Promise<DoctorReport> {
    return this.call<DoctorReport>("doctor");
  }

  listSkills(): Promise<SkillInfo[]> {
    return this.call<{ skills: SkillInfo[] }>("skills.list").then((data) => data.skills ?? []);
  }

  mcpStatus(): Promise<MCPServerStatus[]> {
    return this.call<{ servers: MCPServerStatus[] }>("mcp.status").then((data) => data.servers ?? []);
  }

  reloadMCP(): Promise<MCPServerStatus[]> {
    return this.call<{ servers: MCPServerStatus[] }>("mcp.reload").then((data) => data.servers ?? []);
  }

  listPlugins(): Promise<PluginInfo[]> {
    return this.call<{ plugins: PluginInfo[] }>("plugins.list").then((data) => data.plugins ?? []);
  }

  switchModel(sessionId: string, provider: string, model: string): Promise<boolean> {
    return this.call<{ ok: boolean }>("model.switch", {
      session_id: sessionId,
      provider,
      model,
    }).then((data) => Boolean(data.ok));
  }

  // -------------------------------------------------------------------------
  // Sessions
  // -------------------------------------------------------------------------

  createSession(title = "", sessionId = ""): Promise<Session> {
    return this.call<Session>("session.create", { session_id: sessionId, title });
  }

  listSessions(options: { limit?: number; includeSubagents?: boolean } = {}): Promise<Session[]> {
    const params: Record<string, unknown> = {};
    if (options.limit !== undefined) params.limit = options.limit;
    if (options.includeSubagents !== undefined) params.include_subagents = options.includeSubagents;
    return this.call<{ sessions: Session[] }>("session.list", params).then((data) => data.sessions ?? []);
  }

  renameSession(sessionId: string, title: string): Promise<Session> {
    return this.call<{ session: Session }>("session.rename", { session_id: sessionId, title }).then(
      (data) => data.session,
    );
  }

  deleteSession(sessionId: string): Promise<boolean> {
    return this.call<{ ok: boolean }>("session.delete", { session_id: sessionId }).then((data) => Boolean(data.ok));
  }

  async setMode(sessionId: string, mode: string): Promise<string> {
    const data = await this.call<{ mode: string }>("session.mode", { session_id: sessionId, mode });
    return data.mode;
  }

  async setEffort(sessionId: string, level: string): Promise<string> {
    const data = await this.call<{ level: string }>("session.effort", { session_id: sessionId, level });
    return data.level;
  }

  sessionUsage(sessionId: string): Promise<{ usage: JsonObject; turns: number }> {
    return this.call("session.usage", { session_id: sessionId });
  }

  searchSessions(query: string, limit = 0): Promise<import("./types.js").SearchHit[]> {
    return this.call<{ hits: import("./types.js").SearchHit[] }>("session.search", {
      query,
      limit,
    }).then((data) => data.hits ?? []);
  }

  getChanges(sessionId: string, messageId = ""): Promise<FileSnapshot[]> {
    return this.call<{ changes: FileSnapshot[] }>("session.changes", {
      session_id: sessionId,
      message_id: messageId,
    }).then((data) => data.changes ?? []);
  }

  getDiff(sessionId: string, messageId = "", maxPreviewBytes = 0): Promise<SessionDiff> {
    return this.call<SessionDiff>("session.diff", {
      session_id: sessionId,
      message_id: messageId,
      max_preview_bytes: maxPreviewBytes,
    });
  }

  previewRewind(sessionId: string, messageId: string): Promise<RewindPreview> {
    return this.call<RewindPreview>("session.rewind_preview", {
      session_id: sessionId,
      message_id: messageId,
    });
  }

  exportSession(sessionId: string, format = "markdown"): Promise<{ content: string; format: string }> {
    return this.call<{ content: string; format: string }>("session.export", {
      session_id: sessionId,
      format,
    });
  }

  getHistory(sessionId: string): Promise<MessageHistory> {
    return this.call<MessageHistory>("session.history", { session_id: sessionId });
  }

  getState(sessionId: string): Promise<SessionState> {
    return this.call<SessionState>("session.state", { session_id: sessionId });
  }

  sessionEvents(
    sessionId: string,
    fromSeq = 0,
  ): Promise<{ events: MoteEvent[]; last_seq: number; resync_required: boolean }> {
    return this.call("session.events", { session_id: sessionId, from_seq: fromSeq });
  }

  async runGoal(
    sessionId: string,
    goal: string,
    verify = "",
    maxCycles = 8,
    options: RpcTurnOptions = {},
  ): Promise<Record<string, unknown>> {
    const context: TurnContext = {
      ...(options.onEvent !== undefined ? { onEvent: options.onEvent } : {}),
      ...(options.onApproval !== undefined ? { onApproval: options.onApproval } : {}),
      ...(options.onAsk !== undefined ? { onAsk: options.onAsk } : {}),
    };
    const previous = this.turnContexts.get(sessionId);
    this.turnContexts.set(sessionId, context);
    try {
      return await this.call(
        "goal.run",
        { session_id: sessionId, goal, verify, max_cycles: maxCycles },
        {
          ...(options.timeoutMs !== undefined ? { timeoutMs: options.timeoutMs } : {}),
          ...(options.signal !== undefined ? { signal: options.signal } : {}),
        },
      );
    } finally {
      if (previous) this.turnContexts.set(sessionId, previous);
      else this.turnContexts.delete(sessionId);
    }
  }

  goalStatus(sessionId: string): Promise<Record<string, unknown>> {
    return this.call("goal.status", { session_id: sessionId });
  }

  stopGoal(sessionId: string): Promise<{ stopped: boolean }> {
    return this.call("goal.stop", { session_id: sessionId });
  }

  compact(sessionId: string): Promise<{ head_event_id: string }> {
    return this.call<{ head_event_id: string }>("session.compact", { session_id: sessionId });
  }

  rewind(sessionId: string, messageId: string): Promise<{ restored_files: number }> {
    return this.call<{ restored_files: number }>("session.rewind", {
      session_id: sessionId,
      message_id: messageId,
    });
  }

  fork(sessionId: string, messageId = "", title = ""): Promise<Session> {
    return this.call<Session>("session.fork", {
      session_id: sessionId,
      message_id: messageId,
      title,
    });
  }

  // -------------------------------------------------------------------------
  // Turns, queues, interactions, subagents
  // -------------------------------------------------------------------------

  async runTurn(sessionId: string, prompt: string, options: RpcTurnOptions = {}): Promise<PromptResponse> {
    const context: TurnContext = {
      ...(options.onEvent !== undefined ? { onEvent: options.onEvent } : {}),
      ...(options.onApproval !== undefined ? { onApproval: options.onApproval } : {}),
      ...(options.onAsk !== undefined ? { onAsk: options.onAsk } : {}),
    };
    const key = sessionId;
    const previous = this.turnContexts.get(key);
    this.turnContexts.set(key, context);
    try {
      const params: Record<string, unknown> = { session_id: sessionId, prompt };
      if (options.outputSchema !== undefined) params.output_schema = options.outputSchema;
      if (options.images !== undefined) params.images = options.images;
      return await this.call<PromptResponse>("turn.run", params, {
        ...(options.timeoutMs !== undefined ? { timeoutMs: options.timeoutMs } : {}),
        ...(options.signal !== undefined ? { signal: options.signal } : {}),
      });
    } finally {
      if (previous) this.turnContexts.set(key, previous);
      else this.turnContexts.delete(key);
    }
  }

  steer(sessionId: string, instruction: string): Promise<{ ok: boolean; item: JsonObject }> {
    return this.call("turn.steer", { session_id: sessionId, instruction });
  }

  /** @deprecated For durable enqueue semantics, use the HTTP client with queueMode "enqueue". */
  followup(sessionId: string, prompt: string, images?: ImageAttachment[]): Promise<{ ok: boolean; item: JsonObject }> {
    const params: Record<string, unknown> = { session_id: sessionId, prompt };
    if (images) params.images = images;
    return this.call("turn.followup", params);
  }

  async listQueue(sessionId: string): Promise<QueueState> {
    const data = await this.call<Partial<QueueState>>("queue.list", { session_id: sessionId });
    if (typeof data.revision !== "number" || !Number.isSafeInteger(data.revision) || data.revision < 0) {
      throw new Error("invalid or missing queue revision");
    }
    return { revision: data.revision, steering: data.steering ?? [], followup: data.followup ?? [] };
  }

  updateQueued(
    sessionId: string,
    itemId: string,
    patch: { text?: string; images?: ImageAttachment[]; expectedRevision?: number },
  ): Promise<{ item: JsonObject; revision: number }> {
    const params: JsonObject = { session_id: sessionId, id: itemId };
    if (patch.text !== undefined) params.text = patch.text;
    if (patch.images !== undefined) params.images = patch.images;
    if (patch.expectedRevision !== undefined) params.expected_revision = patch.expectedRevision;
    return this.call("queue.update", params);
  }

  removeQueued(sessionId: string, itemId: string): Promise<boolean> {
    return this.call<{ removed: boolean }>("queue.remove", {
      session_id: sessionId,
      id: itemId,
    }).then((data) => Boolean(data.removed));
  }

  clearQueue(sessionId: string): Promise<boolean> {
    return this.call<{ ok: boolean }>("queue.clear", { session_id: sessionId }).then((data) => Boolean(data.ok));
  }

  cancel(sessionId: string): Promise<boolean> {
    return this.call<{ cancelled: boolean }>("turn.cancel", { session_id: sessionId }).then((data) =>
      Boolean(data.cancelled),
    );
  }

  async listAgents(sessionId: string): Promise<JsonObject[]> {
    const data = await this.call<{ agents: JsonObject[] }>("agents.list", { session_id: sessionId });
    return data.agents ?? [];
  }

  agentReport(sessionId: string, agentId: string): Promise<AgentReport> {
    return this.call<AgentReport>("agents.report", { session_id: sessionId, agent_id: agentId });
  }

  steerAgent(sessionId: string, agentId: string, instruction: string): Promise<boolean> {
    return this.call<{ ok: boolean }>("agents.steer", {
      session_id: sessionId,
      agent_id: agentId,
      instruction,
    }).then((data) => Boolean(data.ok));
  }

  stopAgent(sessionId: string, agentId: string): Promise<boolean> {
    return this.call<{ stopped: boolean }>("agents.stop", {
      session_id: sessionId,
      agent_id: agentId,
    }).then((data) => Boolean(data.stopped));
  }

  async auditList(options: { sessionId?: string; limit?: number } = {}): Promise<AuditEvent[]> {
    const params: Record<string, unknown> = {};
    if (options.sessionId) params.session_id = options.sessionId;
    if (options.limit !== undefined) params.limit = options.limit;
    const data = await this.call<{ audit_events: AuditEvent[] }>("audit.list", params);
    return data.audit_events ?? [];
  }

  // -------------------------------------------------------------------------
  // Shutdown
  // -------------------------------------------------------------------------

  /** Close stdin, wait briefly for a graceful exit, then terminate the child. */
  close(): Promise<void> {
    if (this.closePromise) return this.closePromise;
    this.closePromise = (async () => {
      this.closed = true;
      this.rejectAll(new MoteProcessError("mote rpc client closed"));
      if (this.child.exitCode !== null || this.child.signalCode !== null) return;
      const exited = new Promise<void>((resolve) => {
        if (this.child.exitCode !== null || this.child.signalCode !== null) resolve();
        else this.child.once("exit", () => resolve());
      });
      try {
        this.child.stdin.end();
      } catch {
        // stdin may already be gone
      }
      const grace = await Promise.race([
        exited.then(() => "exited" as const),
        new Promise<"timeout">((resolve) => {
          const timer = setTimeout(() => resolve("timeout"), 500);
          timer.unref?.();
        }),
      ]);
      if (grace === "exited") return;
      try {
        this.child.kill("SIGTERM");
      } catch {
        // process may have exited between check and kill
      }
      const term = await Promise.race([
        exited.then(() => "exited" as const),
        new Promise<"timeout">((resolve) => {
          const timer = setTimeout(() => resolve("timeout"), 2500);
          timer.unref?.();
        }),
      ]);
      if (term === "exited") return;
      try {
        this.child.kill("SIGKILL");
      } catch {
        // already gone
      }
      await exited;
    })();
    return this.closePromise;
  }
}
