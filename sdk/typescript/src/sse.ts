// Minimal, dependency-free Server-Sent Events parser that works with the
// WHATWG Fetch ReadableStream API in Node, browsers, Bun, and Deno.

export interface SSEMessage {
  /** Last event ID seen on the stream (persists across events per spec). */
  id?: string | undefined;
  /** Named event (`event:` field), e.g. `text_delta` or `resync_required`. */
  event?: string | undefined;
  /** Joined `data:` lines. */
  data: string;
  /** Reconnection delay in milliseconds (`retry:` field). */
  retry?: number | undefined;
}

export async function* parseSSE(stream: ReadableStream<Uint8Array>, signal?: AbortSignal): AsyncGenerator<SSEMessage> {
  const reader = stream.getReader();
  const decoder = new TextDecoder("utf-8");
  let buffer = "";
  let dataLines: string[] = [];
  let eventName: string | undefined;
  let lastId: string | undefined;
  let retry: number | undefined;

  const dispatch = (): SSEMessage | undefined => {
    if (dataLines.length === 0) {
      eventName = undefined;
      return undefined;
    }
    const message: SSEMessage = {
      id: lastId,
      event: eventName,
      data: dataLines.join("\n"),
      retry,
    };
    dataLines = [];
    eventName = undefined;
    return message;
  };

  const consumeLine = (rawLine: string): SSEMessage | undefined => {
    const line = rawLine.endsWith("\r") ? rawLine.slice(0, -1) : rawLine;
    if (line === "") {
      return dispatch();
    }
    if (line.startsWith(":")) {
      return undefined; // comment / heartbeat
    }
    const colon = line.indexOf(":");
    const field = colon === -1 ? line : line.slice(0, colon);
    let value = colon === -1 ? "" : line.slice(colon + 1);
    if (value.startsWith(" ")) {
      value = value.slice(1);
    }
    switch (field) {
      case "data":
        dataLines.push(value);
        break;
      case "event":
        eventName = value;
        break;
      case "id":
        if (!value.includes("\0")) {
          lastId = value;
        }
        break;
      case "retry":
        if (/^\d+$/.test(value)) {
          retry = Number.parseInt(value, 10);
        }
        break;
      default:
        break;
    }
    return undefined;
  };

  const abortError = (): unknown => signal?.reason ?? new DOMException("The operation was aborted.", "AbortError");
  const onAbort = () => {
    void reader.cancel(abortError()).catch(() => {});
  };
  if (signal) {
    if (signal.aborted) {
      onAbort();
      reader.releaseLock();
      throw abortError();
    }
    signal.addEventListener("abort", onAbort, { once: true });
  }

  try {
    while (true) {
      if (signal?.aborted) {
        throw abortError();
      }
      const { value, done } = await reader.read();
      if (signal?.aborted) {
        throw abortError();
      }
      if (done) {
        buffer += decoder.decode();
        break;
      }
      buffer += decoder.decode(value, { stream: true });
      let newline: number;
      while ((newline = buffer.indexOf("\n")) !== -1) {
        const line = buffer.slice(0, newline);
        buffer = buffer.slice(newline + 1);
        const message = consumeLine(line);
        if (message) {
          yield message;
        }
      }
    }
    if (buffer.length > 0) {
      const message = consumeLine(buffer);
      buffer = "";
      if (message) {
        yield message;
      }
    }
    const trailing = dispatch();
    if (trailing) {
      yield trailing;
    }
  } finally {
    signal?.removeEventListener("abort", onAbort);
    try {
      await reader.cancel();
    } catch {
      // The stream may already be closed or errored; releasing the reader is
      // all that matters.
    }
    reader.releaseLock();
  }
}
