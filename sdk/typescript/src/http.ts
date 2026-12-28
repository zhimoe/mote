// HTTP + SSE client for a local `mote serve` instance.

import { MoteError, MoteHTTPError, MoteTimeoutError } from "./errors.js";
import {
  runStreamedTurn,
  waitForTurn,
  type RunAdapter,
  type StartPromptOptions,
  type WaitForTurnOptions,
} from "./runner.js";
import { streamEventEndpoint } from "./event-stream.js";
import type {
  AgentReport,
  ApprovalDecision,
  AskResponse,
  AuditEvent,
  Capabilities,
  DoctorReport,
  FileSnapshot,
  FileUpload,
  ImageAttachment,
  JsonObject,
  MCPServerStatus,
  MessageHistory,
  ModelsReport,
  MoteEvent,
  PluginInfo,
  PromptResponse,
  QueuedPrompt,
  QueueState,
  RewindPreview,
  RunResponse,
  RunOptions,
  SearchHit,
  Session,
  SessionDiff,
  SessionState,
  SkillInfo,
  StreamEventsOptions,
  TurnResult,
  TurnRun,
  TurnTrace,
} from "./types.js";

export interface MoteClientOptions {
  /** Base URL of `mote serve`. Default `http://127.0.0.1:4096`. */
  baseUrl?: string;
  /** Bearer token matching `MOTE_SERVE_TOKEN` / `--token`. */
  token?: string;
  /** Extra headers attached to every request. */
  headers?: Record<string, string>;
  /** Custom fetch implementation (testing, proxies, or instrumented runtimes). */
  fetch?: typeof fetch;
  /** Default timeout for non-streaming requests in milliseconds. Default 600000; 0 disables. */
  timeoutMs?: number;
}

export type UploadContent = Uint8Array | ArrayBuffer | Blob | string;

type QueryValue = string | number | boolean | undefined | null;

export interface RequestOptions {
  method?: string;
  json?: unknown;
  body?: BodyInit;
  contentType?: string;
  headers?: Record<string, string>;
  query?: Record<string, QueryValue>;
  signal?: AbortSignal;
  /** Timeout in milliseconds; `null` disables the per-request timeout. */
  timeoutMs?: number | null;
  idempotencyKey?: string;
  requestId?: string;
  accept?: string;
}

export interface PromptOptions {
  /** Wait for the turn to finish instead of returning 202/accepted. Default false. */
  wait?: boolean;
  /** Busy-session behaviour. Default `reject` (HTTP 409). */
  queueMode?: "reject" | "enqueue" | "steer";
  outputSchema?: JsonObject | string;
  images?: ImageAttachment[];
  idempotencyKey?: string;
  requestId?: string;
  signal?: AbortSignal;
}

interface RequestContext {
  res: Response;
  url: string;
  finish: () => void;
  isTimeout: () => boolean;
  externalAborted: () => boolean;
  externalReason: () => unknown;
  timeoutMs: number;
  label: string;
}

function abortError(): Error {
  return new DOMException("The operation was aborted.", "AbortError");
}

function abortReason(signal: AbortSignal | undefined): unknown {
  return signal?.reason ?? abortError();
}

async function readErrorBody(res: Response): Promise<unknown> {
  const text = await res.text().catch(() => "");
  if (!text) return undefined;
  try {
    return JSON.parse(text) as unknown;
  } catch {
    return { error: text };
  }
}

export class MoteClient {
  readonly baseUrl: string;
  token: string;
  private readonly headers: Record<string, string>;
  private readonly fetchImpl: typeof fetch;
  private readonly timeoutMs: number;

  constructor(options: MoteClientOptions = {}) {
    this.baseUrl = (options.baseUrl ?? "http://127.0.0.1:4096").replace(/\/+$/, "");
    this.token = options.token ?? "";
    this.headers = { ...(options.headers ?? {}) };
    const impl = options.fetch ?? globalThis.fetch;
    if (typeof impl !== "function") {
      throw new MoteError("global fetch is unavailable; pass options.fetch or use Node.js 18+");
    }
    this.fetchImpl = impl.bind(globalThis);
    this.timeoutMs = options.timeoutMs ?? 600_000;
  }

  // -------------------------------------------------------------------------
  // Transport plumbing
  // -------------------------------------------------------------------------

  private url(path: string, query?: Record<string, QueryValue>): string {
    const cleanPath = path.startsWith("/") ? path : `/${path}`;
    let out = `${this.baseUrl}${cleanPath}`;
    if (query) {
      const params = new URLSearchParams();
      for (const [key, value] of Object.entries(query)) {
        if (value !== undefined && value !== null) params.set(key, String(value));
      }
      const encoded = params.toString();
      if (encoded) out += `?${encoded}`;
    }
    return out;
  }

  private sessionPath(sessionId: string, action = ""): string {
    const base = `/api/v1/sessions/${encodeURIComponent(sessionId)}`;
    return action ? `${base}/${action}` : base;
  }

  private async begin(path: string, options: RequestOptions = {}): Promise<RequestContext> {
    const headers = new Headers(this.headers);
    if (this.token) headers.set("Authorization", `Bearer ${this.token}`);
    if (options.idempotencyKey) headers.set("Idempotency-Key", options.idempotencyKey);
    if (options.requestId) headers.set("X-Request-ID", options.requestId);
    if (options.accept) headers.set("Accept", options.accept);
    for (const [key, value] of Object.entries(options.headers ?? {})) headers.set(key, value);

    let body = options.body;
    if (options.json !== undefined) {
      headers.set("Content-Type", "application/json");
      body = JSON.stringify(options.json);
    } else if (options.contentType) {
      headers.set("Content-Type", options.contentType);
    }

    const method = options.method ?? (body !== undefined ? "POST" : "GET");
    const url = this.url(path, options.query);
    const timeoutMs = options.timeoutMs === null ? 0 : (options.timeoutMs ?? this.timeoutMs);
    const controller = new AbortController();
    const external = options.signal;
    let timedOut = false;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const onAbort = () => controller.abort(external?.reason);
    if (external) {
      if (external.aborted) controller.abort(external.reason);
      else external.addEventListener("abort", onAbort, { once: true });
    }
    if (timeoutMs > 0) {
      timer = setTimeout(() => {
        timedOut = true;
        controller.abort(new MoteTimeoutError(`${method} ${path} timed out after ${timeoutMs}ms`));
      }, timeoutMs);
    }
    const finish = () => {
      if (timer !== undefined) clearTimeout(timer);
      external?.removeEventListener("abort", onAbort);
    };
    try {
      const res = await this.fetchImpl(url, {
        method,
        headers,
        ...(body === undefined ? {} : { body }),
        signal: controller.signal,
      });
      return {
        res,
        url,
        finish,
        isTimeout: () => timedOut,
        externalAborted: () => external?.aborted === true,
        externalReason: () => abortReason(external),
        timeoutMs,
        label: `${method} ${path}`,
      };
    } catch (error) {
      finish();
      if (timedOut) throw new MoteTimeoutError(`${method} ${path} timed out after ${timeoutMs}ms`);
      if (external?.aborted) throw abortReason(external);
      throw error;
    }
  }

  private mapAbort(error: unknown, ctx: RequestContext): unknown {
    if (ctx.isTimeout()) {
      return new MoteTimeoutError(`${ctx.label} timed out after ${ctx.timeoutMs}ms`);
    }
    if (ctx.externalAborted()) {
      return ctx.externalReason();
    }
    return error;
  }

  private async request<T>(method: string, path: string, options: RequestOptions = {}): Promise<T> {
    const ctx = await this.begin(path, { ...options, method });
    try {
      if (!ctx.res.ok) {
        const body = await readErrorBody(ctx.res);
        throw new MoteHTTPError(ctx.url, ctx.res.status, body, ctx.res.headers);
      }
      if (ctx.res.status === 204) return undefined as T;
      const text = await ctx.res.text();
      if (!text) return undefined as T;
      try {
        return JSON.parse(text) as T;
      } catch (error) {
        throw new MoteError(`invalid JSON response from ${ctx.label}`, { cause: error });
      }
    } catch (error) {
      throw this.mapAbort(error, ctx);
    } finally {
      ctx.finish();
    }
  }

  private async requestBytes(path: string, options: RequestOptions = {}): Promise<Uint8Array> {
    const ctx = await this.begin(path, options);
    try {
      if (!ctx.res.ok) {
        const body = await readErrorBody(ctx.res);
        throw new MoteHTTPError(ctx.url, ctx.res.status, body, ctx.res.headers);
      }
      return new Uint8Array(await ctx.res.arrayBuffer());
    } catch (error) {
      throw this.mapAbort(error, ctx);
    } finally {
      ctx.finish();
    }
  }

  // -------------------------------------------------------------------------
  // Health, capabilities, models, diagnostics
  // -------------------------------------------------------------------------

  health(): Promise<{ status: string; version: string }> {
    return this.request("GET", "/health");
  }

  /** Probe `/readyz`; returns false on a 503 or connection failure. */
  async readyz(): Promise<boolean> {
    try {
      const ctx = await this.begin("/readyz", { method: "GET" });
      try {
        await ctx.res.text().catch(() => "");
        return ctx.res.ok;
      } finally {
        ctx.finish();
      }
    } catch {
      return false;
    }
  }

  capabilities(): Promise<Capabilities> {
    return this.request("GET", "/api/v1/capabilities");
  }

  models(sessionId?: string): Promise<ModelsReport> {
    return this.request("GET", "/api/v1/models", {
      query: { session_id: sessionId },
    });
  }

  async skills(): Promise<SkillInfo[]> {
    const data = await this.request<{ skills: SkillInfo[] }>("GET", "/api/v1/skills");
    return data.skills ?? [];
  }

  async mcpStatus(): Promise<MCPServerStatus[]> {
    const data = await this.request<{ servers: MCPServerStatus[] }>("GET", "/api/v1/mcp");
    return data.servers ?? [];
  }

  async plugins(): Promise<PluginInfo[]> {
    const data = await this.request<{ plugins: PluginInfo[] }>("GET", "/api/v1/plugins");
    return data.plugins ?? [];
  }

  doctor(): Promise<DoctorReport> {
    return this.request("GET", "/api/v1/doctor");
  }

  audit(options: { sessionId?: string; limit?: number } = {}): Promise<AuditEvent[]> {
    return this.request<{ audit_events: AuditEvent[] }>("GET", "/api/v1/audit", {
      query: {
        session_id: options.sessionId || undefined,
        limit: options.limit,
      },
    }).then((data) => data.audit_events ?? []);
  }

  /** Hot-reload MCP servers and plugins; resolves with the refreshed doctor report. */
  reload(): Promise<DoctorReport> {
    return this.request("POST", "/api/v1/reload", { json: {} });
  }

  switchModel(sessionId: string, provider: string, model: string): Promise<{ provider: string; model: string }> {
    return this.request("POST", "/api/v1/model", {
      json: { session_id: sessionId, provider, model },
    });
  }

  async setMode(sessionId: string, mode: string): Promise<string> {
    const data = await this.request<{ mode: string }>("POST", "/api/v1/mode", {
      json: { session_id: sessionId, mode },
    });
    return data.mode;
  }

  // -------------------------------------------------------------------------
  // Sessions
  // -------------------------------------------------------------------------

  createSession(options: { id?: string; title?: string } = {}): Promise<Session> {
    return this.request("POST", "/api/v1/sessions", {
      json: { ...(options.id !== undefined ? { id: options.id } : {}), title: options.title ?? "" },
    });
  }

  async listSessions(): Promise<Session[]> {
    const data = await this.request<{ sessions: Session[] }>("GET", "/api/v1/sessions");
    return data.sessions ?? [];
  }

  deleteSession(sessionId: string, options: { purgeFiles?: boolean } = {}): Promise<void> {
    return this.request("DELETE", this.sessionPath(sessionId), {
      ...(options.purgeFiles ? { query: { purge_files: "true" } } : {}),
    });
  }

  async renameSession(sessionId: string, title: string): Promise<Session> {
    const data = await this.request<{ session: Session }>("POST", this.sessionPath(sessionId, "rename"), {
      json: { title },
    });
    return data.session;
  }

  getState(sessionId: string): Promise<SessionState> {
    return this.request("GET", this.sessionPath(sessionId, "state"));
  }

  getMessages(sessionId: string): Promise<MessageHistory> {
    return this.request("GET", this.sessionPath(sessionId, "messages"));
  }

  async getTraces(sessionId: string): Promise<TurnTrace[]> {
    const data = await this.request<{ traces: TurnTrace[] }>("GET", this.sessionPath(sessionId, "traces"));
    return data.traces ?? [];
  }

  async searchSessions(query: string, limit?: number): Promise<SearchHit[]> {
    const data = await this.request<{ hits: SearchHit[] }>("GET", "/api/v1/sessions/search", {
      query: { q: query, limit },
    });
    return data.hits ?? [];
  }

  async setEffort(sessionId: string, level: string): Promise<string> {
    const data = await this.request<{ level: string }>("POST", this.sessionPath(sessionId, "effort"), {
      json: { level },
    });
    return data.level;
  }

  getUsage(sessionId: string): Promise<{ usage: JsonObject; turns: number }> {
    return this.request("GET", this.sessionPath(sessionId, "usage"));
  }

  async getChanges(sessionId: string, messageId?: string): Promise<FileSnapshot[]> {
    const data = await this.request<{ changes: FileSnapshot[] }>("GET", this.sessionPath(sessionId, "changes"), {
      query: { message_id: messageId },
    });
    return data.changes ?? [];
  }

  getDiff(sessionId: string, options: { messageId?: string; maxPreviewBytes?: number } = {}): Promise<SessionDiff> {
    return this.request("GET", this.sessionPath(sessionId, "diff"), {
      query: {
        message_id: options.messageId,
        max_preview_bytes: options.maxPreviewBytes,
      },
    });
  }

  previewRewind(sessionId: string, messageId: string): Promise<RewindPreview> {
    return this.request("POST", this.sessionPath(sessionId, "rewind/preview"), {
      json: { message_id: messageId },
    });
  }

  exportSession(
    sessionId: string,
    format: "markdown" | "json" | (string & {}) = "markdown",
  ): Promise<{ format: string; content: string }> {
    return this.request("GET", this.sessionPath(sessionId, "export"), {
      query: { format },
    });
  }

  forkSession(sessionId: string, options: { messageId?: string; title?: string } = {}): Promise<Session> {
    return this.request("POST", this.sessionPath(sessionId, "fork"), {
      json: { message_id: options.messageId ?? "", title: options.title ?? "" },
    });
  }

  rewind(sessionId: string, messageId: string): Promise<{ restored_files: number }> {
    return this.request("POST", this.sessionPath(sessionId, "rewind"), {
      json: { message_id: messageId },
    });
  }

  startGoal(
    sessionId: string,
    goal: string,
    verify = "",
    maxCycles = 8,
    maxCostUsd = 0,
  ): Promise<{ run_id: string; goal_id: string }> {
    const body: Record<string, unknown> = { goal, verify, max_cycles: maxCycles };
    if (maxCostUsd > 0) body.max_cost_usd = maxCostUsd;
    return this.request("POST", this.sessionPath(sessionId, "goal"), { json: body });
  }

  goalStatus(sessionId: string): Promise<Record<string, unknown>> {
    return this.request("GET", this.sessionPath(sessionId, "goal"));
  }

  stopGoal(sessionId: string): Promise<{ stopped: boolean }> {
    return this.request("POST", this.sessionPath(sessionId, "goal/stop"), { json: {} });
  }

  compact(sessionId: string): Promise<{ head_event_id: string }> {
    return this.request("POST", this.sessionPath(sessionId, "compact"), { json: {} });
  }

  // -------------------------------------------------------------------------
  // Turns, queues, interactions
  // -------------------------------------------------------------------------

  prompt(sessionId: string, prompt: string, options: PromptOptions = {}): Promise<PromptResponse> {
    return this.request("POST", this.sessionPath(sessionId, "prompt"), {
      json: {
        prompt,
        wait: options.wait ?? false,
        queue_mode: options.queueMode ?? "reject",
        ...(options.outputSchema !== undefined ? { output_schema: options.outputSchema } : {}),
        ...(options.images !== undefined ? { images: options.images } : {}),
      },
      idempotencyKey: options.idempotencyKey ?? "",
      requestId: options.requestId ?? "",
      ...(options.signal !== undefined ? { signal: options.signal } : {}),
    });
  }

  /**
   * High-level streaming turn: captures the session cursor, submits the prompt,
   * answers approvals/asks while consuming SSE events, and resolves with the
   * assembled text, tool calls, usage, and trace.
   */
  run(sessionId: string, prompt: string, options: RunOptions = {}): Promise<TurnResult> {
    const adapter: RunAdapter = {
      getState: (sid) => this.getState(sid),
      startPrompt: (sid, text, opts: StartPromptOptions) => this.prompt(sid, text, opts),
      streamEvents: (sid, opts) => this.streamEvents(sid, opts),
      approve: (id, decision) => this.approve(id, decision),
      answer: (id, response) => this.answer(id, response),
      getRun: (sid, turnId) => this.getRun(sid, turnId),
      getTraces: (sid) => this.getTraces(sid),
      getMessages: (sid) => this.getMessages(sid),
      cancel: (sid) => this.cancel(sid),
    };
    return runStreamedTurn(adapter, sessionId, prompt, options);
  }

  steer(
    sessionId: string,
    instruction: string,
  ): Promise<{
    ok: boolean;
    outcome?: string;
    item?: QueuedPrompt | JsonObject | null;
    session_id?: string;
    trace?: TurnTrace;
  }> {
    return this.request("POST", this.sessionPath(sessionId, "steer"), {
      json: { instruction },
    });
  }

  cancel(sessionId: string): Promise<{ cancelled: boolean }> {
    return this.request("POST", this.sessionPath(sessionId, "cancel"), { json: {} });
  }

  getRun(sessionId: string, turnId: string): Promise<TurnRun> {
    return this.request("GET", this.sessionPath(sessionId, `runs/${encodeURIComponent(turnId)}`));
  }

  retry(sessionId: string, turnId: string, idempotencyKey: string): Promise<RunResponse> {
    return this.request("POST", this.sessionPath(sessionId, `runs/${encodeURIComponent(turnId)}/retry`), {
      idempotencyKey,
      json: {},
    });
  }

  waitForTurn(sessionId: string, turnId: string, options?: WaitForTurnOptions): Promise<TurnRun> {
    return waitForTurn({ getRun: (sid, tid) => this.getRun(sid, tid) }, sessionId, turnId, options);
  }

  async queue(sessionId: string): Promise<QueueState> {
    const data = await this.request<Partial<QueueState>>("GET", this.sessionPath(sessionId, "queue"));
    if (typeof data.revision !== "number" || !Number.isSafeInteger(data.revision) || data.revision < 0) {
      throw new Error("invalid or missing queue revision");
    }
    return { revision: data.revision, steering: data.steering ?? [], followup: data.followup ?? [] };
  }

  updateQueueItem(
    sessionId: string,
    itemId: string,
    patch: { text?: string; images?: ImageAttachment[]; expectedRevision?: number },
  ): Promise<{ item: JsonObject; revision: number }> {
    const json: JsonObject = {};
    if (patch.text !== undefined) json.text = patch.text;
    if (patch.images !== undefined) json.images = patch.images;
    if (patch.expectedRevision !== undefined) json.expected_revision = patch.expectedRevision;
    return this.request("PATCH", this.sessionPath(sessionId, `queue/${encodeURIComponent(itemId)}`), { json });
  }

  async withdraw(sessionId: string, itemId: string): Promise<boolean> {
    const data = await this.request<{ removed: boolean }>(
      "DELETE",
      this.sessionPath(sessionId, `queue/${encodeURIComponent(itemId)}`),
    );
    return Boolean(data.removed);
  }

  clearQueue(sessionId: string): Promise<{ ok: boolean }> {
    return this.request("POST", this.sessionPath(sessionId, "queue/clear"), { json: {} });
  }

  /** @deprecated Use prompt with queueMode "enqueue" to continue after cancellation. */
  followup(sessionId: string, prompt: string, images?: ImageAttachment[]): Promise<{ ok: boolean; item: JsonObject }> {
    return this.request("POST", this.sessionPath(sessionId, "followup"), {
      json: { prompt, ...(images ? { images } : {}) },
    });
  }

  approve(approvalId: string, decision: boolean | ApprovalDecision): Promise<{ ok: boolean }> {
    const body: ApprovalDecision =
      typeof decision === "boolean"
        ? { approved: decision }
        : {
            approved: decision.approved,
            ...(decision.always_allow !== undefined ? { always_allow: decision.always_allow } : {}),
            ...(decision.reason !== undefined ? { reason: decision.reason } : {}),
          };
    return this.request("POST", `/api/v1/approvals/${encodeURIComponent(approvalId)}`, { json: body });
  }

  answer(askId: string, answer: string | AskResponse): Promise<{ ok: boolean }> {
    const body: AskResponse = typeof answer === "string" ? { answer } : answer;
    return this.request("POST", `/api/v1/asks/${encodeURIComponent(askId)}`, { json: body });
  }

  // -------------------------------------------------------------------------
  // Subagents
  // -------------------------------------------------------------------------

  async listAgents(sessionId: string): Promise<JsonObject[]> {
    const data = await this.request<{ agents: JsonObject[] }>("GET", this.sessionPath(sessionId, "agents"));
    return data.agents ?? [];
  }

  agentReport(sessionId: string, agentId: string): Promise<AgentReport> {
    return this.request("GET", this.sessionPath(sessionId, `agents/${encodeURIComponent(agentId)}`));
  }

  steerAgent(sessionId: string, agentId: string, instruction: string): Promise<{ ok: boolean }> {
    return this.request("POST", this.sessionPath(sessionId, `agents/${encodeURIComponent(agentId)}/steer`), {
      json: { instruction },
    });
  }

  async stopAgent(sessionId: string, agentId: string): Promise<boolean> {
    const data = await this.request<{ stopped: boolean }>(
      "POST",
      this.sessionPath(sessionId, `agents/${encodeURIComponent(agentId)}/stop`),
      { json: {} },
    );
    return Boolean(data.stopped);
  }

  // -------------------------------------------------------------------------
  // Files, uploads, artifacts
  // -------------------------------------------------------------------------

  upload(sessionId: string, name: string, content: UploadContent): Promise<FileUpload> {
    return this.request("POST", this.sessionPath(sessionId, "uploads"), {
      query: { name },
      body: content as BodyInit,
      contentType: "application/octet-stream",
    });
  }

  registerInput(sessionId: string, path: string, sha256: string): Promise<FileUpload> {
    return this.request("POST", this.sessionPath(sessionId, "uploads/register"), {
      json: { path, sha256 },
    });
  }

  async artifacts(sessionId: string): Promise<FileUpload[]> {
    const data = await this.request<{ artifacts: FileUpload[] }>("GET", this.sessionPath(sessionId, "artifacts"));
    return data.artifacts ?? [];
  }

  download(sessionId: string, artifactId: string): Promise<Uint8Array> {
    return this.requestBytes(this.sessionPath(sessionId, `artifacts/${encodeURIComponent(artifactId)}`));
  }

  // -------------------------------------------------------------------------
  // Event streaming
  // -------------------------------------------------------------------------

  /**
   * Consume session events as SSE. Pass `lastEventId` to resume after a
   * sequence number; `reconnect` resumes automatically with Last-Event-ID and
   * backoff. Use `for await (...) { break; }` to close the stream.
   */
  streamEvents(sessionId: string, options: StreamEventsOptions = {}): AsyncGenerator<MoteEvent> {
    const url = this.url(`/api/v1/sessions/${encodeURIComponent(sessionId)}/events`);
    return streamEventEndpoint({
      fetchImpl: this.fetchImpl,
      url,
      options,
      buildHeaders: (lastEventId) => {
        const headers = new Headers(this.headers);
        if (this.token) headers.set("Authorization", `Bearer ${this.token}`);
        headers.set("Accept", "text/event-stream");
        headers.set("Cache-Control", "no-cache");
        if (lastEventId !== undefined) headers.set("Last-Event-ID", lastEventId);
        return headers;
      },
    });
  }
}
