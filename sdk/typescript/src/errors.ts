/** Base class for all SDK errors. */
export class MoteError extends Error {
  /** Stable machine-readable error code when the transport provides one. */
  code?: string;

  constructor(message: string, options?: { code?: string | undefined; cause?: unknown }) {
    super(message, options?.cause === undefined ? undefined : { cause: options.cause });
    this.name = "MoteError";
    if (options?.code !== undefined) this.code = options.code;
    Object.setPrototypeOf(this, new.target.prototype);
  }
}

/** A non-2xx response from `mote serve`, the gateway, or a signed object URL. */
export class MoteHTTPError extends MoteError {
  readonly status: number;
  readonly body: unknown;
  /** Parsed server message (`error` field when available). */
  readonly serverMessage: string;
  readonly requestId?: string;
  readonly retryAfter?: string;
  readonly url: string;

  constructor(url: string, status: number, body: unknown, headers: Headers, serverMessage?: string) {
    const parsedMessage =
      serverMessage ??
      (typeof body === "object" &&
      body !== null &&
      "error" in body &&
      typeof (body as { error: unknown }).error === "string"
        ? (body as { error: string }).error
        : undefined) ??
      `HTTP ${status}`;
    super(parsedMessage, {
      code:
        typeof body === "object" &&
        body !== null &&
        "code" in body &&
        typeof (body as { code: unknown }).code === "string"
          ? (body as { code: string }).code
          : undefined,
    });
    this.name = "MoteHTTPError";
    this.status = status;
    this.body = body;
    this.serverMessage = parsedMessage;
    this.url = url;
    const requestId = headers.get("x-request-id");
    if (requestId !== null) this.requestId = requestId;
    const retryAfter = headers.get("retry-after");
    if (retryAfter !== null) this.retryAfter = retryAfter;
  }
}

/** JSON-RPC error returned by `mote rpc`. */
export class MoteRPCError extends MoteError {
  readonly rpcCode: number;
  readonly data?: unknown;

  constructor(code: number, message: string, data?: unknown) {
    super(message, { code: `rpc_${code}` });
    this.name = "MoteRPCError";
    this.rpcCode = code;
    this.data = data;
  }
}

/** An SSE stream failed, ended early, or asked the client to resync. */
export class MoteStreamError extends MoteError {
  readonly resyncRequired: boolean;

  constructor(message: string, options?: { code?: string; resyncRequired?: boolean; cause?: unknown }) {
    super(message, options);
    this.name = "MoteStreamError";
    this.resyncRequired = options?.resyncRequired ?? false;
  }
}

/** A request exceeded its configured timeout. */
export class MoteTimeoutError extends MoteError {
  constructor(message: string, options?: { cause?: unknown }) {
    super(message, { code: "timeout", cause: options?.cause });
    this.name = "MoteTimeoutError";
  }
}

/** The `mote rpc` child process exited, closed, or failed to start. */
export class MoteProcessError extends MoteError {
  readonly exitCode?: number | null;
  readonly signal?: string | null;

  constructor(message: string, options?: { exitCode?: number | null; signal?: string | null; cause?: unknown }) {
    super(message, { code: "process_closed", cause: options?.cause });
    this.name = "MoteProcessError";
    if (options?.exitCode !== undefined) this.exitCode = options.exitCode;
    if (options?.signal !== undefined) this.signal = options.signal;
  }
}
