// Client for `mote-gateway` — the multi-tenant control plane in front of
// per-workspace `mote serve` workers. Handles user auth, workspace isolation,
// quota-aware sessions, SSE streaming, interaction proxies, and signed files.

import { MoteError, MoteHTTPError, MoteTimeoutError } from "./errors.js";
import { streamEventEndpoint } from "./event-stream.js";
import {
  runStreamedTurn,
  waitForTurn,
  type RunAdapter,
  type StartPromptOptions,
  type WaitForTurnOptions,
} from "./runner.js";
import type {
  ApprovalDecision,
  AskResponse,
  GatewayAuthResponse,
  GatewayDownloadURL,
  GatewayFileRecord,
  GatewayMembership,
  GatewayQuotas,
  GatewaySessionRecord,
  GatewayUploadInit,
  GatewayUsage,
  GatewayUser,
  GatewayWorkspace,
  ImageAttachment,
  JsonObject,
  MessageHistory,
  MoteEvent,
  PromptResponse,
  QueueState,
  RunOptions,
  Session,
  SessionState,
  StreamEventsOptions,
  TurnResult,
  TurnRun,
  TurnTrace,
} from "./types.js";

export interface MoteGatewayClientOptions {
  /** Base URL of `mote-gateway`. Default `http://127.0.0.1:8090`. */
  baseUrl?: string;
  /** Bearer token from `register`/`login`. */
  token?: string;
  headers?: Record<string, string>;
  fetch?: typeof fetch;
  /** Default timeout for non-streaming requests in milliseconds. Default 600000; 0 disables. */
  timeoutMs?: number;
}

type QueryValue = string | number | boolean | undefined | null;

interface GatewayRequestOptions {
  method?: string;
  json?: unknown;
  body?: BodyInit;
  contentType?: string;
  headers?: Record<string, string>;
  query?: Record<string, QueryValue>;
  signal?: AbortSignal;
  timeoutMs?: number | null;
  idempotencyKey?: string;
  requestId?: string;
  accept?: string;
}

export interface GatewayPromptOptions {
  wait?: boolean;
  queueMode?: "reject" | "enqueue" | "steer";
  outputSchema?: JsonObject | string;
  images?: ImageAttachment[];
  idempotencyKey?: string;
  requestId?: string;
  signal?: AbortSignal;
}

export type GatewayUploadContent = Uint8Array | ArrayBuffer | Blob | string;

interface GatewayRequestContext {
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

async function readErrorBody(res: Response): Promise<unknown> {
  const text = await res.text().catch(() => "");
  if (!text) return undefined;
  try {
    return JSON.parse(text) as unknown;
  } catch {
    return { error: text };
  }
}

async function sha256Hex(data: Uint8Array): Promise<string> {
  const subtle = globalThis.crypto?.subtle;
  if (!subtle) {
    throw new MoteError("Web Crypto (crypto.subtle) is required to hash uploads; pass a precomputed sha256 instead");
  }
  const digest = await subtle.digest("SHA-256", data as unknown as BufferSource);
  return Array.from(new Uint8Array(digest), (byte) => byte.toString(16).padStart(2, "0")).join("");
}

function toBytes(content: GatewayUploadContent): Uint8Array {
  if (typeof content === "string") return new TextEncoder().encode(content);
  if (content instanceof Uint8Array) return content;
  if (content instanceof ArrayBuffer) return new Uint8Array(content);
  throw new MoteError("signed upload expects bytes or a string; use upload() for Blob content");
}

export class MoteGatewayClient {
  readonly baseUrl: string;
  token: string;
  private readonly headers: Record<string, string>;
  private readonly fetchImpl: typeof fetch;
  private readonly timeoutMs: number;

  constructor(options: MoteGatewayClientOptions = {}) {
    this.baseUrl = (options.baseUrl ?? "http://127.0.0.1:8090").replace(/\/+$/, "");
    this.token = options.token ?? "";
    this.headers = { ...(options.headers ?? {}) };
    const impl = options.fetch ?? globalThis.fetch;
    if (typeof impl !== "function") {
      throw new MoteError("global fetch is unavailable; pass options.fetch or use Node.js 20+");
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

  private workspacePath(workspaceId: string, action = ""): string {
    const base = `/api/workspaces/${encodeURIComponent(workspaceId)}`;
    return action ? `${base}/${action}` : base;
  }

  private sessionPath(workspaceId: string, sessionId: string, action = ""): string {
    const base = `${this.workspacePath(workspaceId, "sessions")}/${encodeURIComponent(sessionId)}`;
    return action ? `${base}/${action}` : base;
  }

  private absolute(urlOrPath: string): string {
    if (/^https?:\/\//i.test(urlOrPath)) return urlOrPath;
    return this.url(urlOrPath);
  }

  private async begin(path: string, options: GatewayRequestOptions = {}): Promise<GatewayRequestContext> {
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
        externalReason: () => external?.reason ?? abortError(),
        timeoutMs,
        label: `${method} ${path}`,
      };
    } catch (error) {
      finish();
      if (timedOut) throw new MoteTimeoutError(`${method} ${path} timed out after ${timeoutMs}ms`);
      if (external?.aborted) throw external.reason ?? abortError();
      throw error;
    }
  }

  private mapAbort(error: unknown, ctx: GatewayRequestContext): unknown {
    if (ctx.isTimeout()) return new MoteTimeoutError(`${ctx.label} timed out after ${ctx.timeoutMs}ms`);
    if (ctx.externalAborted()) return ctx.externalReason();
    return error;
  }

  private async request<T>(method: string, path: string, options: GatewayRequestOptions = {}): Promise<T> {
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

  private async requestBytes(path: string, options: GatewayRequestOptions = {}): Promise<Uint8Array> {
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
  // Authentication
  // -------------------------------------------------------------------------

  async register(input: {
    email: string;
    password: string;
    name?: string;
    tenantName?: string;
  }): Promise<GatewayAuthResponse> {
    const result = await this.request<GatewayAuthResponse>("POST", "/api/auth/register", {
      json: {
        email: input.email,
        password: input.password,
        name: input.name ?? "",
        tenant_name: input.tenantName ?? "",
      },
    });
    this.token = result.token;
    return result;
  }

  async login(email: string, password: string): Promise<GatewayAuthResponse> {
    const result = await this.request<GatewayAuthResponse>("POST", "/api/auth/login", {
      json: { email, password },
    });
    this.token = result.token;
    return result;
  }

  async logout(): Promise<void> {
    await this.request("POST", "/api/auth/logout", { json: {} });
    this.token = "";
  }

  me(): Promise<{ user: GatewayUser; memberships: GatewayMembership[] }> {
    return this.request("GET", "/api/auth/me");
  }

  // -------------------------------------------------------------------------
  // Tenants and workspaces
  // -------------------------------------------------------------------------

  async listMembers(tenantId: string): Promise<GatewayMembership[]> {
    const data = await this.request<{ members: GatewayMembership[] }>(
      "GET",
      `/api/tenants/${encodeURIComponent(tenantId)}/members`,
    );
    return data.members ?? [];
  }

  createMember(
    tenantId: string,
    input: { email: string; password: string; name?: string; role?: string },
  ): Promise<{ user: GatewayUser; role: string }> {
    return this.request("POST", `/api/tenants/${encodeURIComponent(tenantId)}/members`, {
      json: {
        email: input.email,
        password: input.password,
        name: input.name ?? "",
        role: input.role ?? "member",
      },
    });
  }

  async listWorkspaces(tenantId: string): Promise<GatewayWorkspace[]> {
    const data = await this.request<{ workspaces: GatewayWorkspace[] }>(
      "GET",
      `/api/tenants/${encodeURIComponent(tenantId)}/workspaces`,
    );
    return data.workspaces ?? [];
  }

  createWorkspace(tenantId: string, input: { name: string; quotas?: GatewayQuotas }): Promise<GatewayWorkspace> {
    return this.request("POST", `/api/tenants/${encodeURIComponent(tenantId)}/workspaces`, {
      json: { name: input.name, quotas: input.quotas ?? {} },
    });
  }

  getWorkspace(workspaceId: string): Promise<GatewayWorkspace> {
    return this.request("GET", this.workspacePath(workspaceId));
  }

  deleteWorkspace(workspaceId: string): Promise<void> {
    return this.request("DELETE", this.workspacePath(workspaceId));
  }

  usage(workspaceId: string): Promise<GatewayUsage> {
    return this.request("GET", this.workspacePath(workspaceId, "usage"));
  }

  // -------------------------------------------------------------------------
  // Sessions and turns
  // -------------------------------------------------------------------------

  async listSessions(workspaceId: string): Promise<GatewaySessionRecord[]> {
    const data = await this.request<{ sessions: GatewaySessionRecord[] }>(
      "GET",
      this.workspacePath(workspaceId, "sessions"),
    );
    return data.sessions ?? [];
  }

  createSession(workspaceId: string, options: { id?: string; title?: string } = {}): Promise<Session> {
    const body: Record<string, unknown> = { title: options.title ?? "" };
    if (options.id !== undefined) body.id = options.id;
    return this.request("POST", this.workspacePath(workspaceId, "sessions"), { json: body });
  }

  deleteSession(workspaceId: string, sessionId: string): Promise<void> {
    return this.request("DELETE", this.sessionPath(workspaceId, sessionId));
  }

  async renameSession(workspaceId: string, sessionId: string, title: string): Promise<Session> {
    const data = await this.request<{ session: Session }>("POST", this.sessionPath(workspaceId, sessionId, "rename"), {
      json: { title },
    });
    return data.session;
  }

  getState(workspaceId: string, sessionId: string): Promise<SessionState> {
    return this.request("GET", this.sessionPath(workspaceId, sessionId, "state"));
  }

  getMessages(workspaceId: string, sessionId: string): Promise<MessageHistory> {
    return this.request("GET", this.sessionPath(workspaceId, sessionId, "messages"));
  }

  async getTraces(workspaceId: string, sessionId: string): Promise<TurnTrace[]> {
    const data = await this.request<{ traces: TurnTrace[] }>("GET", this.sessionPath(workspaceId, sessionId, "traces"));
    return data.traces ?? [];
  }

  async getQueue(workspaceId: string, sessionId: string): Promise<QueueState> {
    const data = await this.request<Partial<QueueState>>("GET", this.sessionPath(workspaceId, sessionId, "queue"));
    return {
      ...(typeof data.revision === "number" ? { revision: data.revision } : {}),
      steering: data.steering ?? [],
      followup: data.followup ?? [],
    };
  }

  getRun(workspaceId: string, sessionId: string, turnId: string): Promise<TurnRun> {
    return this.request("GET", this.sessionPath(workspaceId, sessionId, `runs/${encodeURIComponent(turnId)}`));
  }

  prompt(
    workspaceId: string,
    sessionId: string,
    prompt: string,
    options: GatewayPromptOptions = {},
  ): Promise<PromptResponse> {
    return this.request("POST", this.sessionPath(workspaceId, sessionId, "prompt"), {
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

  /** High-level streaming turn through the gateway (approvals/asks answered via workspace proxies). */
  run(workspaceId: string, sessionId: string, prompt: string, options: RunOptions = {}): Promise<TurnResult> {
    const adapter: RunAdapter = {
      getState: (sid) => this.getState(workspaceId, sid),
      startPrompt: (sid, text, opts: StartPromptOptions) => this.prompt(workspaceId, sid, text, opts),
      streamEvents: (sid, opts) => this.streamEvents(workspaceId, sid, opts),
      approve: (id, decision) => this.approve(workspaceId, id, decision),
      answer: (id, response) => this.answer(workspaceId, id, response),
      getRun: (sid, tid) => this.getRun(workspaceId, sid, tid),
      getTraces: (sid) => this.getTraces(workspaceId, sid),
      getMessages: (sid) => this.getMessages(workspaceId, sid),
      cancel: (sid) => this.cancel(workspaceId, sid),
    };
    return runStreamedTurn(adapter, sessionId, prompt, options);
  }

  waitForTurn(workspaceId: string, sessionId: string, turnId: string, options?: WaitForTurnOptions): Promise<TurnRun> {
    return waitForTurn({ getRun: (sid, tid) => this.getRun(workspaceId, sid, tid) }, sessionId, turnId, options);
  }

  cancel(workspaceId: string, sessionId: string): Promise<{ cancelled: boolean }> {
    return this.request("POST", this.sessionPath(workspaceId, sessionId, "cancel"), { json: {} });
  }

  steer(workspaceId: string, sessionId: string, instruction: string): Promise<{ ok: boolean; item: JsonObject }> {
    return this.request("POST", this.sessionPath(workspaceId, sessionId, "steer"), {
      json: { instruction },
    });
  }

  compact(workspaceId: string, sessionId: string): Promise<{ head_event_id: string }> {
    return this.request("POST", this.sessionPath(workspaceId, sessionId, "compact"), { json: {} });
  }

  forkSession(
    workspaceId: string,
    sessionId: string,
    options: { messageId?: string; title?: string } = {},
  ): Promise<Session> {
    return this.request("POST", this.sessionPath(workspaceId, sessionId, "fork"), {
      json: { message_id: options.messageId ?? "", title: options.title ?? "" },
    });
  }

  rewind(workspaceId: string, sessionId: string, messageId: string): Promise<{ restored_files: number }> {
    return this.request("POST", this.sessionPath(workspaceId, sessionId, "rewind"), {
      json: { message_id: messageId },
    });
  }

  approve(workspaceId: string, approvalId: string, decision: boolean | ApprovalDecision): Promise<{ ok: boolean }> {
    const body: ApprovalDecision =
      typeof decision === "boolean"
        ? { approved: decision }
        : {
            approved: decision.approved,
            ...(decision.always_allow !== undefined ? { always_allow: decision.always_allow } : {}),
            ...(decision.reason !== undefined ? { reason: decision.reason } : {}),
          };
    return this.request("POST", `${this.workspacePath(workspaceId, "approvals")}/${encodeURIComponent(approvalId)}`, {
      json: body,
    });
  }

  answer(workspaceId: string, askId: string, answer: string | AskResponse): Promise<{ ok: boolean }> {
    const body: AskResponse = typeof answer === "string" ? { answer } : answer;
    return this.request("POST", `${this.workspacePath(workspaceId, "asks")}/${encodeURIComponent(askId)}`, {
      json: body,
    });
  }

  // -------------------------------------------------------------------------
  // Event streaming
  // -------------------------------------------------------------------------

  streamEvents(workspaceId: string, sessionId: string, options: StreamEventsOptions = {}): AsyncGenerator<MoteEvent> {
    const url = this.url(
      `/api/workspaces/${encodeURIComponent(workspaceId)}/sessions/${encodeURIComponent(sessionId)}/events`,
    );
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

  // -------------------------------------------------------------------------
  // Files and signed object URLs
  // -------------------------------------------------------------------------

  upload(
    workspaceId: string,
    sessionId: string,
    name: string,
    content: GatewayUploadContent,
  ): Promise<GatewayFileRecord> {
    return this.request("POST", this.sessionPath(workspaceId, sessionId, "uploads"), {
      query: { name },
      body: content as BodyInit,
      contentType: "application/octet-stream",
    });
  }

  initUpload(
    workspaceId: string,
    sessionId: string,
    input: { name: string; size: number; sha256: string },
  ): Promise<GatewayUploadInit> {
    return this.request("POST", this.sessionPath(workspaceId, sessionId, "uploads/init"), {
      json: input,
    });
  }

  /** PUT bytes to a signed upload URL (no Bearer token required). */
  async putUpload(
    uploadUrl: string,
    content: GatewayUploadContent,
    options: { signal?: AbortSignal; timeoutMs?: number } = {},
  ): Promise<{ id: string; size: number; sha256: string; status: string }> {
    const url = this.absolute(uploadUrl);
    const timeoutMs = options.timeoutMs ?? this.timeoutMs;
    const controller = new AbortController();
    let timedOut = false;
    const timer =
      timeoutMs > 0
        ? setTimeout(() => {
            timedOut = true;
            controller.abort();
          }, timeoutMs)
        : undefined;
    const onAbort = () => controller.abort(options.signal?.reason);
    if (options.signal) {
      if (options.signal.aborted) controller.abort(options.signal.reason);
      else options.signal.addEventListener("abort", onAbort, { once: true });
    }
    try {
      const res = await this.fetchImpl(url, {
        method: "PUT",
        headers: { "Content-Type": "application/octet-stream" },
        body: content as BodyInit,
        signal: controller.signal,
      });
      if (!res.ok) {
        const body = await readErrorBody(res);
        throw new MoteHTTPError(res.url || uploadUrl, res.status, body, res.headers);
      }
      return (await res.json()) as { id: string; size: number; sha256: string; status: string };
    } catch (error) {
      if (timedOut) {
        throw new MoteTimeoutError(`PUT ${url} timed out after ${timeoutMs}ms`, { cause: error });
      }
      throw error;
    } finally {
      if (timer !== undefined) clearTimeout(timer);
      options.signal?.removeEventListener("abort", onAbort);
    }
  }

  completeUpload(workspaceId: string, sessionId: string, fileId: string): Promise<GatewayFileRecord> {
    return this.request(
      "POST",
      this.sessionPath(workspaceId, sessionId, `uploads/${encodeURIComponent(fileId)}/complete`),
      { json: {} },
    );
  }

  /** Three-step direct-to-object-storage upload: hash, sign, PUT, complete. */
  async uploadSigned(
    workspaceId: string,
    sessionId: string,
    name: string,
    content: GatewayUploadContent,
    sha256?: string,
  ): Promise<GatewayFileRecord> {
    const bytes = toBytes(content);
    const digest = sha256 ?? (await sha256Hex(bytes));
    const init = await this.initUpload(workspaceId, sessionId, {
      name,
      size: bytes.byteLength,
      sha256: digest,
    });
    await this.putUpload(init.upload_url, bytes);
    return this.completeUpload(workspaceId, sessionId, init.id);
  }

  async artifacts(workspaceId: string, sessionId: string): Promise<GatewayFileRecord[]> {
    const data = await this.request<{ artifacts: GatewayFileRecord[] }>(
      "GET",
      this.sessionPath(workspaceId, sessionId, "artifacts"),
    );
    return data.artifacts ?? [];
  }

  downloadArtifact(workspaceId: string, sessionId: string, artifactId: string): Promise<Uint8Array> {
    return this.requestBytes(this.sessionPath(workspaceId, sessionId, `artifacts/${encodeURIComponent(artifactId)}`));
  }

  downloadUrl(workspaceId: string, fileId: string): Promise<GatewayDownloadURL> {
    return this.request(
      "POST",
      `${this.workspacePath(workspaceId, "files")}/${encodeURIComponent(fileId)}/download-url`,
      { json: {} },
    );
  }

  /** Download bytes from a signed object URL (no Bearer token required). */
  async downloadSigned(
    urlOrPath: string,
    options: { signal?: AbortSignal; timeoutMs?: number } = {},
  ): Promise<Uint8Array> {
    const url = this.absolute(urlOrPath);
    const timeoutMs = options.timeoutMs ?? this.timeoutMs;
    const controller = new AbortController();
    let timedOut = false;
    const timer =
      timeoutMs > 0
        ? setTimeout(() => {
            timedOut = true;
            controller.abort();
          }, timeoutMs)
        : undefined;
    const onAbort = () => controller.abort(options.signal?.reason);
    if (options.signal) {
      if (options.signal.aborted) controller.abort(options.signal.reason);
      else options.signal.addEventListener("abort", onAbort, { once: true });
    }
    try {
      const res = await this.fetchImpl(url, { method: "GET", signal: controller.signal });
      if (!res.ok) {
        const body = await readErrorBody(res);
        throw new MoteHTTPError(res.url || url, res.status, body, res.headers);
      }
      return new Uint8Array(await res.arrayBuffer());
    } catch (error) {
      if (timedOut) {
        throw new MoteTimeoutError(`GET ${url} timed out after ${timeoutMs}ms`, { cause: error });
      }
      throw error;
    } finally {
      if (timer !== undefined) clearTimeout(timer);
      options.signal?.removeEventListener("abort", onAbort);
    }
  }
}
