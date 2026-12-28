// Reusable SSE event-stream reader with Last-Event-ID resume and backoff.

import { MoteHTTPError, MoteStreamError } from "./errors.js";
import { abortableSleep } from "./runner.js";
import { parseSSE } from "./sse.js";
import type { MoteEvent, ReconnectOptions, StreamEventsOptions } from "./types.js";

export interface EventStreamEndpoint {
  fetchImpl: typeof fetch;
  url: string;
  buildHeaders: (lastEventId: string | undefined) => Headers;
  options: StreamEventsOptions;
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

export async function* streamEventEndpoint(endpoint: EventStreamEndpoint): AsyncGenerator<MoteEvent> {
  const { fetchImpl, url, buildHeaders, options } = endpoint;
  const reconnectOpt: ReconnectOptions | undefined =
    typeof options.reconnect === "object" ? options.reconnect : options.reconnect ? {} : undefined;
  const maxAttempts = reconnectOpt?.attempts ?? 5;
  const baseDelay = reconnectOpt?.baseDelayMs ?? 250;
  const maxDelay = reconnectOpt?.maxDelayMs ?? 5000;
  let lastEventId = options.lastEventId !== undefined ? String(options.lastEventId) : undefined;
  let attempt = 0;

  const controller = new AbortController();
  const external = options.signal;
  const onExternalAbort = () => controller.abort(external?.reason);
  if (external) {
    if (external.aborted) controller.abort(external.reason);
    else external.addEventListener("abort", onExternalAbort, { once: true });
  }

  try {
    while (true) {
      let shouldRetry = false;
      let retryError: unknown;
      try {
        const res = await fetchImpl(url, {
          headers: buildHeaders(lastEventId),
          signal: controller.signal,
        });
        if (!res.ok) {
          const body = await readErrorBody(res);
          const error = new MoteHTTPError(url, res.status, body, res.headers);
          if (res.status >= 500 && reconnectOpt) {
            shouldRetry = true;
            retryError = error;
          } else {
            throw error;
          }
        } else {
          if (!res.body) throw new MoteStreamError("event stream response has no body");
          for await (const message of parseSSE(res.body, controller.signal)) {
            if (message.event === "resync_required") {
              throw new MoteStreamError("event cursor is too old; fetch session state and resume from last_seq", {
                code: "resync_required",
                resyncRequired: true,
              });
            }
            if (!message.data) continue;
            let event: MoteEvent;
            try {
              event = JSON.parse(message.data) as MoteEvent;
            } catch (error) {
              throw new MoteStreamError("invalid JSON in event stream", { code: "invalid_json", cause: error });
            }
            if ((event as { type?: string }).type === "resync_required") {
              throw new MoteStreamError("event cursor is too old; fetch session state and resume from last_seq", {
                code: "resync_required",
                resyncRequired: true,
              });
            }
            if (typeof event.seq === "number") lastEventId = String(event.seq);
            else if (message.id !== undefined) lastEventId = message.id;
            attempt = 0;
            yield event;
          }
          if (!controller.signal.aborted && reconnectOpt) {
            shouldRetry = true;
            retryError = new MoteStreamError("event stream ended; reconnecting");
          }
        }
      } catch (error) {
        if (controller.signal.aborted) {
          if (external?.aborted) throw abortReason(external);
          return;
        }
        if (error instanceof MoteStreamError && (error.resyncRequired || error.code === "invalid_json")) throw error;
        if (error instanceof MoteHTTPError && error.status < 500) throw error;
        if (!reconnectOpt) throw error;
        shouldRetry = true;
        retryError = error;
      }
      if (!shouldRetry) return;
      attempt += 1;
      if (attempt > maxAttempts) {
        throw retryError instanceof Error
          ? retryError
          : new MoteStreamError("event stream reconnect attempts exhausted");
      }
      const delay = Math.min(maxDelay, baseDelay * 2 ** (attempt - 1));
      reconnectOpt?.onReconnect?.({
        attempt,
        delayMs: delay,
        ...(lastEventId !== undefined ? { lastEventId } : {}),
        error: retryError,
      });
      try {
        await abortableSleep(delay, controller.signal);
      } catch (error) {
        if (external?.aborted) throw abortReason(external);
        throw error;
      }
    }
  } finally {
    external?.removeEventListener("abort", onExternalAbort);
    controller.abort();
  }
}
