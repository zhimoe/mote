// Shared high-level turn runner used by both the local `mote serve` client and
// the multi-tenant gateway client. It captures the session cursor before the
// prompt, streams SSE events, answers approvals/asks through the same
// transport, and returns a rich TurnResult.

import { MoteHTTPError, MoteStreamError, MoteTimeoutError } from "./errors.js";
import type {
  ApprovalDecision,
  ApprovalHandler,
  ApprovalRequest,
  AskHandler,
  AskRequest,
  AskResponse,
  ImageAttachment,
  JsonObject,
  MessageHistory,
  MoteEvent,
  PromptResponse,
  RiskLevel,
  RunOptions,
  SessionState,
  StopReason,
  StreamEventsOptions,
  ToolCallRecord,
  ToolStatus,
  TurnResult,
  TurnRun,
  TurnTrace,
  Usage,
} from "./types.js";

export interface StartPromptOptions {
  wait: false;
  queueMode?: "reject" | "enqueue";
  outputSchema?: JsonObject | string;
  images?: ImageAttachment[];
  idempotencyKey?: string;
  requestId?: string;
  signal?: AbortSignal;
}

export interface RunAdapter {
  getState(sessionId: string): Promise<SessionState>;
  startPrompt(sessionId: string, prompt: string, options: StartPromptOptions): Promise<PromptResponse>;
  streamEvents(sessionId: string, options: StreamEventsOptions): AsyncGenerator<MoteEvent>;
  approve(approvalId: string, decision: ApprovalDecision): Promise<unknown>;
  answer(askId: string, response: AskResponse): Promise<unknown>;
  getRun(sessionId: string, turnId: string): Promise<TurnRun>;
  getTraces(sessionId: string): Promise<TurnTrace[]>;
  getMessages?(sessionId: string): Promise<MessageHistory>;
  cancel?(sessionId: string): Promise<unknown>;
}

function isAbortError(error: unknown): boolean {
  if (!error || typeof error !== "object") return false;
  const name = (error as { name?: unknown }).name;
  return name === "AbortError";
}

function normalizeDecision(value: ApprovalDecision | boolean | undefined): ApprovalDecision {
  if (typeof value === "boolean") return { approved: value };
  if (value && typeof value === "object") {
    return {
      approved: Boolean(value.approved),
      always_allow: Boolean(value.always_allow),
      ...(value.reason !== undefined ? { reason: value.reason } : {}),
    };
  }
  return { approved: false, reason: "no approval handler registered" };
}

function normalizeAskResponse(value: string | AskResponse | undefined): AskResponse {
  if (typeof value === "string") return { answer: value };
  if (value && typeof value === "object") return value;
  return { cancelled: true };
}

export async function resolveApproval(
  handler: ApprovalHandler | undefined,
  request: ApprovalRequest,
): Promise<ApprovalDecision> {
  if (!handler) return normalizeDecision(undefined);
  try {
    return normalizeDecision(await handler(request));
  } catch (error) {
    const message = error instanceof Error ? error.message : String(error);
    return { approved: false, reason: `approval handler failed: ${message}` };
  }
}

export async function resolveAsk(handler: AskHandler | undefined, request: AskRequest): Promise<AskResponse> {
  if (!handler) return normalizeAskResponse(undefined);
  try {
    return normalizeAskResponse(await handler(request));
  } catch {
    return { cancelled: true };
  }
}

function approvalFromEvent(event: MoteEvent<Record<string, unknown>>): ApprovalRequest {
  const p = (event.payload ?? {}) as Record<string, unknown>;
  const args = p.args && typeof p.args === "object" ? (p.args as JsonObject) : undefined;
  const sessionId = typeof p.session_id === "string" && p.session_id ? p.session_id : event.session_id;
  const turnId = typeof p.turn_id === "string" ? p.turn_id : event.turn_id;
  return {
    approval_id: String(p.approval_id ?? ""),
    session_id: sessionId,
    ...(turnId !== undefined ? { turn_id: turnId } : {}),
    tool_name: String(p.tool_name ?? ""),
    risk_level: (typeof p.risk_level === "string" && p.risk_level ? p.risk_level : "exec") as RiskLevel,
    summary: String(p.summary ?? ""),
    ...(typeof p.diff === "string" ? { diff: p.diff } : {}),
    ...(args !== undefined ? { args } : {}),
  };
}

function askFromEvent(event: MoteEvent<Record<string, unknown>>): AskRequest {
  const p = (event.payload ?? {}) as Record<string, unknown>;
  const sessionId = typeof p.session_id === "string" && p.session_id ? p.session_id : event.session_id;
  const turnId = typeof p.turn_id === "string" ? p.turn_id : event.turn_id;
  return {
    ask_id: String(p.ask_id ?? ""),
    session_id: sessionId,
    ...(turnId !== undefined ? { turn_id: turnId } : {}),
    ...(typeof p.question === "string" ? { question: p.question } : {}),
    ...(Array.isArray(p.options) ? { options: p.options.map(String) } : {}),
    multiple: Boolean(p.multiple),
    allow_other: Boolean(p.allow_other),
    ...(Array.isArray(p.questions) ? { questions: p.questions as AskRequest["questions"] & object } : {}),
  };
}

function upsertCall(calls: ToolCallRecord[], callId: string, toolName: string): ToolCallRecord {
  let record = calls.find((c) => c.callId === callId);
  if (!record) {
    record = { callId, toolName };
    calls.push(record);
  } else if (toolName && !record.toolName) {
    record.toolName = toolName;
  }
  return record;
}

/**
 * Run one turn through a transport adapter and resolve with the assembled
 * result. Events are delivered to `onEvent` in arrival order while approvals
 * and structured questions are answered through `onApproval`/`onAsk`.
 */
export async function runStreamedTurn(
  adapter: RunAdapter,
  sessionId: string,
  prompt: string,
  options: RunOptions = {},
): Promise<TurnResult> {
  const state = await adapter.getState(sessionId);
  const cursor = state.last_seq;

  const promptResponse: PromptResponse = await adapter.startPrompt(sessionId, prompt, {
    wait: false,
    queueMode: options.queueMode ?? "reject",
    ...(options.outputSchema !== undefined ? { outputSchema: options.outputSchema } : {}),
    ...(options.images !== undefined ? { images: options.images } : {}),
    ...(options.idempotencyKey !== undefined ? { idempotencyKey: options.idempotencyKey } : {}),
    ...(options.requestId !== undefined ? { requestId: options.requestId } : {}),
    ...(options.signal !== undefined ? { signal: options.signal } : {}),
  });
  const turnId = promptResponse.trace.turn_id;

  // An idempotency replay can point at a turn that already finished, in which
  // case no fresh `done` event will arrive after the captured cursor.
  let existingRun: TurnRun | undefined;
  try {
    existingRun = await adapter.getRun(sessionId, turnId);
  } catch {
    existingRun = undefined;
  }
  const terminalRun =
    existingRun && (existingRun.status === "finished" || existingRun.status === "interrupted")
      ? existingRun
      : undefined;

  const collectTerminal = async (run: TurnRun): Promise<TurnResult> => {
    const [traces, history] = await Promise.all([
      adapter.getTraces(sessionId).catch(() => [] as TurnTrace[]),
      adapter.getMessages ? adapter.getMessages(sessionId).catch(() => undefined) : Promise.resolve(undefined),
    ]);
    const trace = traces.find((item) => item.turn_id === turnId);
    let text = "";
    let thinking = "";
    if (history) {
      for (let index = history.messages.length - 1; index >= 0; index -= 1) {
        const message = history.messages[index];
        if (!message) continue;
        if (message.role === "user" && message.kind !== "steer") {
          break;
        }
        if (message.role === "assistant" && message.content) {
          text = message.content;
          thinking = message.thinking ?? "";
          break;
        }
      }
    }
    return {
      sessionId,
      turnId,
      events: [],
      text,
      thinking,
      toolCalls: [],
      stopReason: run.stop_reason ?? trace?.stop_reason,
      steps: trace?.steps,
      durationMs: trace?.duration_ms,
      usage: trace?.usage,
      error: trace?.error,
      trace,
      run,
    };
  };

  const events: MoteEvent[] = [];
  const toolCalls: ToolCallRecord[] = [];
  let text = "";
  let thinking = "";
  let stopReason: StopReason | undefined;
  let steps: number | undefined;
  let durationMs: number | undefined;
  let usage: Usage | undefined;
  let errorMessage: string | undefined;
  let doneSeen = false;

  const reconnect = options.autoReconnect === false ? false : { attempts: 8, baseDelayMs: 200, maxDelayMs: 4000 };

  const streamController = new AbortController();
  const external = options.signal;
  const onExternalAbort = () => streamController.abort(external?.reason);
  if (external) {
    if (external.aborted) streamController.abort(external.reason);
    else external.addEventListener("abort", onExternalAbort, { once: true });
  }
  let idleTimer: ReturnType<typeof setTimeout> | undefined;
  let timeoutTimer: ReturnType<typeof setTimeout> | undefined;
  let idleAborted = false;
  let timedOut = false;
  const clearIdleTimer = () => {
    if (idleTimer !== undefined) {
      clearTimeout(idleTimer);
      idleTimer = undefined;
    }
  };
  const clearTimeoutTimer = () => {
    if (timeoutTimer !== undefined) {
      clearTimeout(timeoutTimer);
      timeoutTimer = undefined;
    }
  };
  if (terminalRun) {
    // Give a fresh (but very fast) turn a short window to replay its buffered
    // events; if nothing arrives, treat this as a finished replay.
    idleTimer = setTimeout(() => {
      idleAborted = true;
      streamController.abort();
    }, 500);
  } else {
    const turnTimeoutMs = options.timeoutMs ?? 600_000;
    if (turnTimeoutMs > 0) {
      timeoutTimer = setTimeout(() => {
        timedOut = true;
        streamController.abort(new MoteTimeoutError(`turn ${turnId} timed out after ${turnTimeoutMs}ms`));
      }, turnTimeoutMs);
    }
  }

  try {
    const stream = adapter.streamEvents(sessionId, {
      lastEventId: String(cursor),
      signal: streamController.signal,
      reconnect,
    });
    for await (const event of stream) {
      clearIdleTimer();
      events.push(event);
      if (options.onEvent) {
        await options.onEvent(event);
      }
      const wrapped = event as MoteEvent<Record<string, unknown>>;
      const p = (wrapped.payload ?? {}) as Record<string, unknown>;
      const relevant = !wrapped.turn_id || wrapped.turn_id === turnId;

      switch (wrapped.type) {
        case "text_delta":
          if (relevant && typeof p.text === "string") text += p.text;
          break;
        case "thinking_delta":
          if (relevant && typeof p.text === "string") thinking += p.text;
          break;
        case "tool_call_start":
          if (relevant && typeof p.call_id === "string") {
            const record = upsertCall(toolCalls, p.call_id, String(p.tool_name ?? ""));
            if (typeof p.risk_level === "string") record.riskLevel = p.risk_level as RiskLevel;
            if (p.args && typeof p.args === "object") record.args = p.args as JsonObject;
          }
          break;
        case "tool_call_result":
          if (relevant && typeof p.call_id === "string") {
            const record = upsertCall(toolCalls, p.call_id, String(p.tool_name ?? ""));
            if (typeof p.tool_name === "string" && p.tool_name) record.toolName = p.tool_name;
            if (typeof p.status === "string") record.status = p.status as ToolStatus;
            if (typeof p.is_error === "boolean") record.isError = p.is_error;
            if (typeof p.content === "string") record.content = p.content;
            if (typeof p.duration_ms === "number") record.durationMs = p.duration_ms;
            if (typeof p.exit_code === "number" || p.exit_code === null) record.exitCode = p.exit_code;
            if (typeof p.timed_out === "boolean") record.timedOut = p.timed_out;
            if (typeof p.spill_path === "string") record.spillPath = p.spill_path;
          }
          break;
        case "approval_required": {
          if (!relevant) break;
          const request = approvalFromEvent(wrapped);
          const decision = await resolveApproval(options.onApproval, request);
          try {
            await adapter.approve(request.approval_id, decision);
          } catch (error) {
            // 409 means the interaction was cancelled or already resolved.
            if (!(error instanceof MoteHTTPError && error.status === 409)) throw error;
          }
          break;
        }
        case "ask_required": {
          if (!relevant) break;
          const request = askFromEvent(wrapped);
          const response = await resolveAsk(options.onAsk, request);
          try {
            await adapter.answer(request.ask_id, response);
          } catch (error) {
            if (!(error instanceof MoteHTTPError && error.status === 409)) throw error;
          }
          break;
        }
        case "error":
          if (relevant && typeof p.error === "string") errorMessage = p.error;
          break;
        case "done":
          if (relevant) {
            doneSeen = true;
            if (typeof p.stop_reason === "string") stopReason = p.stop_reason as StopReason;
            if (typeof p.steps === "number") steps = p.steps;
            if (typeof p.duration_ms === "number") durationMs = p.duration_ms;
            if (p.usage && typeof p.usage === "object") usage = p.usage as Usage;
          }
          break;
        default:
          break;
      }
      if (doneSeen) break;
    }
  } catch (error) {
    if (idleAborted && terminalRun) {
      // Expected: no replay events for a finished idempotent turn.
      return await collectTerminal(terminalRun);
    }
    if (timedOut) {
      throw new MoteTimeoutError(`turn ${turnId} timed out`);
    }
    if (isAbortError(error) && external?.aborted) {
      if (options.cancelOnAbort !== false && adapter.cancel) {
        try {
          await adapter.cancel(sessionId);
        } catch {
          // Best-effort cancellation; surface the original abort.
        }
      }
    }
    throw error;
  } finally {
    clearIdleTimer();
    clearTimeoutTimer();
    external?.removeEventListener("abort", onExternalAbort);
    streamController.abort();
  }

  if (!doneSeen) {
    if (timedOut) {
      throw new MoteTimeoutError(`turn ${turnId} timed out`);
    }
    if (terminalRun) return await collectTerminal(terminalRun);
    throw new MoteStreamError(`event stream ended before turn ${turnId} completed`);
  }

  const [trace, run] = await Promise.all([
    adapter
      .getTraces(sessionId)
      .then((traces) => traces.find((item) => item.turn_id === turnId))
      .catch(() => undefined),
    adapter.getRun(sessionId, turnId).catch(() => undefined),
  ]);

  return {
    sessionId,
    turnId,
    events,
    text,
    thinking,
    toolCalls,
    stopReason: stopReason ?? trace?.stop_reason ?? run?.stop_reason,
    steps: steps ?? trace?.steps,
    durationMs: durationMs ?? trace?.duration_ms,
    usage: usage ?? trace?.usage,
    error: errorMessage ?? trace?.error,
    trace,
    run,
  };
}

export interface WaitForTurnOptions {
  timeoutMs?: number;
  pollMs?: number;
  signal?: AbortSignal;
}

function abortableSleep(ms: number, signal?: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    if (signal?.aborted) {
      reject(signal.reason ?? new DOMException("The operation was aborted.", "AbortError"));
      return;
    }
    const timer = setTimeout(() => {
      signal?.removeEventListener("abort", onAbort);
      resolve();
    }, ms);
    const onAbort = () => {
      clearTimeout(timer);
      reject(signal?.reason ?? new DOMException("The operation was aborted.", "AbortError"));
    };
    signal?.addEventListener("abort", onAbort, { once: true });
  });
}

export { abortableSleep };

/** Poll `getRun` until the turn reaches `finished` or `interrupted`. */
export async function waitForTurn(
  adapter: Pick<RunAdapter, "getRun">,
  sessionId: string,
  turnId: string,
  options: WaitForTurnOptions = {},
): Promise<TurnRun> {
  const timeoutMs = options.timeoutMs ?? 600_000;
  const pollMs = options.pollMs ?? 200;
  const deadline = Date.now() + timeoutMs;
  while (true) {
    if (options.signal?.aborted) {
      throw options.signal.reason ?? new DOMException("The operation was aborted.", "AbortError");
    }
    const last = await adapter.getRun(sessionId, turnId);
    if (last.status === "finished" || last.status === "interrupted") {
      return last;
    }
    if (Date.now() >= deadline) {
      throw new MoteTimeoutError(`turn ${turnId} did not finish within ${timeoutMs}ms (status: ${last.status})`);
    }
    await abortableSleep(pollMs, options.signal);
  }
}
