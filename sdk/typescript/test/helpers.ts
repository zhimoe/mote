import { spawn, type ChildProcessWithoutNullStreams } from "node:child_process";
import { randomBytes } from "node:crypto";
import { mkdtemp, rm, writeFile } from "node:fs/promises";
import { createServer, type IncomingMessage, type ServerResponse } from "node:http";
import { createServer as createNetServer } from "node:net";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { MoteClient } from "../src/index.js";
import { MoteRpcClient } from "../src/rpc.js";

export function moteBinary(): string {
  if (process.env.MOTE_TEST_BIN) return process.env.MOTE_TEST_BIN;
  const here = fileURLToPath(import.meta.url);
  // Compiled tests live in sdk/typescript/dist-test/test/helpers.js; popping
  // the file name plus four directory segments lands on the repository root.
  return resolve(here, "../../../../../bin/mote");
}

export async function freePort(): Promise<number> {
  return new Promise((resolvePort, reject) => {
    const server = createNetServer();
    server.once("error", reject);
    server.listen(0, "127.0.0.1", () => {
      const address = server.address();
      if (!address || typeof address === "string") {
        server.close();
        reject(new Error("could not allocate a port"));
        return;
      }
      const { port } = address;
      server.close(() => resolvePort(port));
    });
  });
}

export interface MockToolCall {
  function?: {
    name?: string;
    arguments?: string;
  };
}

export interface MockChatMessage {
  role?: string;
  content?: unknown;
  tool_calls?: MockToolCall[];
}

export interface ModelServer {
  url: string;
  close: () => Promise<void>;
  requests: Array<Record<string, unknown>>;
}

interface ModelResponseSpec {
  status?: number;
  delta?: Record<string, unknown>;
  finish?: string;
}

function chooseResponse(body: Record<string, unknown>): ModelResponseSpec {
  if (body.stream === false) {
    return { status: 400 };
  }
  const messages: MockChatMessage[] = Array.isArray(body.messages) ? (body.messages as MockChatMessage[]) : [];
  const last = messages[messages.length - 1] ?? {};
  const content = typeof last.content === "string" ? last.content : "";
  const callsAsk = messages.some(
    (m) => Array.isArray(m.tool_calls) && m.tool_calls.some((c) => c?.function?.name === "ask_question"),
  );
  const callsSearch = messages.some(
    (m) => Array.isArray(m.tool_calls) && m.tool_calls.some((c) => c?.function?.name === "tool_search"),
  );
  if (last.role === "user" && content === "fail") {
    return { status: 400 };
  }
  if (callsAsk && last.role === "tool" && content !== "please ask") {
    return { delta: { content: "answered" }, finish: "stop" };
  }
  if (last.role === "tool" && callsSearch && !callsAsk && content !== "please ask") {
    return {
      delta: {
        tool_calls: [
          {
            index: 0,
            id: "call_ask",
            type: "function",
            function: {
              name: "ask_question",
              arguments: JSON.stringify({ question: "Pick a color", options: ["red", "blue"] }),
            },
          },
        ],
      },
      finish: "tool_calls",
    };
  }
  if (last.role === "user" && content === "ask") {
    return {
      delta: {
        tool_calls: [
          {
            index: 0,
            id: "call_search",
            type: "function",
            function: { name: "tool_search", arguments: JSON.stringify({ query: "ask_question" }) },
          },
        ],
      },
      finish: "tool_calls",
    };
  }
  if (last.role === "user" && content === "write") {
    return {
      delta: {
        tool_calls: [
          {
            index: 0,
            id: "call_write",
            type: "function",
            function: {
              name: "write_file",
              arguments: JSON.stringify({ path: "out.txt", content: "ok" }),
            },
          },
        ],
      },
      finish: "tool_calls",
    };
  }
  return { delta: { content: "ok" }, finish: "stop" };
}

/** Minimal OpenAI-compatible streaming endpoint for deterministic SDK tests. */
export async function createModelServer(): Promise<ModelServer> {
  const requests: Array<Record<string, unknown>> = [];
  const server = createServer((req: IncomingMessage, res: ServerResponse) => {
    const chunks: Buffer[] = [];
    req.on("data", (chunk: Buffer) => chunks.push(chunk));
    req.on("end", () => {
      let body: Record<string, unknown> = {};
      try {
        body = JSON.parse(Buffer.concat(chunks).toString("utf8")) as Record<string, unknown>;
      } catch {
        body = {};
      }
      requests.push(body);
      const spec = chooseResponse(body);
      if (spec.status) {
        res.statusCode = spec.status;
        res.end("model fixture error");
        return;
      }
      res.writeHead(200, { "Content-Type": "text/event-stream" });
      const frame = {
        choices: [{ delta: spec.delta ?? {}, finish_reason: spec.finish ?? "stop" }],
      };
      res.write(`data: ${JSON.stringify(frame)}\n\ndata: [DONE]\n\n`);
      res.end();
    });
  });
  await new Promise<void>((resolveReady) => server.listen(0, "127.0.0.1", resolveReady));
  const address = server.address();
  if (!address || typeof address === "string") throw new Error("model server did not bind");
  return {
    url: `http://127.0.0.1:${address.port}`,
    requests,
    close: () =>
      new Promise<void>((resolveClosed) => {
        server.close(() => resolveClosed());
        server.closeAllConnections?.();
      }),
  };
}

export interface TempHome {
  home: string;
  cleanup: () => Promise<void>;
}

export async function makeHome(modelUrl: string): Promise<TempHome> {
  const home = await mkdtemp(join(tmpdir(), "mote-ts-"));
  await writeFile(
    join(home, "config.json"),
    JSON.stringify({
      profiles: { deepseek: { base_url: modelUrl } },
      permissions: { mode: "auto", ask: ["write_file"] },
    }),
  );
  return {
    home,
    cleanup: () => rm(home, { recursive: true, force: true }),
  };
}

export function baseEnv(home: string, extra: Record<string, string> = {}): Record<string, string> {
  return {
    PATH: process.env.PATH ?? "",
    HOME: home,
    MOTE_DATA_DIR: home,
    MOTE_CONFIG_DIR: home,
    // Do not let background package installation race fixture cleanup.
    MOTE_DISABLE_RUNTIME_ENV: "1",
    DEEPSEEK_API_KEY: "local-fixture",
    ...extra,
  };
}

export interface RunningServe {
  client: MoteClient;
  baseUrl: string;
  token: string;
  stop: () => Promise<void>;
  stderr: () => string;
}

export async function startServe(home: string): Promise<RunningServe> {
  const token = randomBytes(24).toString("hex");
  const binary = moteBinary();
  const args = [
    "serve",
    "--port",
    "0",
    "--print-ready",
    "--exit-on-stdin-close",
    "--workspace",
    home,
    "--files",
    "--provider",
    "deepseek",
    "--model",
    "deepseek-flash",
    "--no-mcp",
  ];
  const child: ChildProcessWithoutNullStreams = spawn(binary, args, {
    env: baseEnv(home, { MOTE_SERVE_TOKEN: token }),
    stdio: ["pipe", "pipe", "pipe"],
  });
  let stderr = "";
  child.stderr.setEncoding("utf8");
  child.stderr.on("data", (chunk: string) => {
    stderr += chunk;
  });
  child.stdout.setEncoding("utf8");
  let exited = false;
  child.once("exit", () => {
    exited = true;
  });

  const baseUrl = await new Promise<string>((resolveUrl, rejectUrl) => {
    let stdoutBuf = "";
    const timer = setTimeout(() => {
      try {
        child.kill("SIGKILL");
      } catch {
        // ignore
      }
      rejectUrl(new Error(`mote serve never became ready: ${stderr}`));
    }, 10_000);

    const onData = (chunk: string) => {
      stdoutBuf += chunk;
      const nl = stdoutBuf.indexOf("\n");
      if (nl === -1) return;
      const line = stdoutBuf.slice(0, nl).trim();
      cleanupListeners();
      try {
        const parsed = JSON.parse(line) as { type?: string; url?: string };
        if (parsed.type !== "ready" || !parsed.url) {
          rejectUrl(new Error(`unexpected ready payload: ${line}`));
          return;
        }
        resolveUrl(parsed.url);
      } catch (err) {
        rejectUrl(new Error(`invalid ready JSON ${line}: ${String(err)}`));
      }
    };
    const onExit = () => {
      cleanupListeners();
      rejectUrl(new Error(`mote serve exited before ready: ${stderr}`));
    };
    const cleanupListeners = () => {
      clearTimeout(timer);
      child.stdout.off("data", onData);
      child.off("exit", onExit);
      // Drain any future stdout output so pipe never blocks.
      child.stdout.resume();
    };

    child.stdout.on("data", onData);
    child.once("exit", onExit);
  });

  const client = new MoteClient({ baseUrl, token });
  return {
    client,
    baseUrl,
    token,
    stderr: () => stderr,
    stop: async () => {
      if (exited) return;
      const done = new Promise<void>((resolveExit) => child.once("exit", () => resolveExit()));
      child.stdin.end();
      const result = await Promise.race([
        done.then(() => "exited" as const),
        new Promise<"timeout">((resolveTimeout) => setTimeout(() => resolveTimeout("timeout"), 4000)),
      ]);
      if (result === "timeout") {
        child.kill("SIGKILL");
        await done;
      }
    },
  };
}

export async function startRpc(home: string): Promise<MoteRpcClient> {
  return MoteRpcClient.start({
    binary: moteBinary(),
    args: ["--workspace", home, "--provider", "deepseek", "--model", "deepseek-flash", "--no-mcp"],
    cwd: home,
    env: baseEnv(home),
  });
}

/** Wait until `check` returns a truthy value or throw after a timeout. */
export async function until<T>(
  check: () => Promise<T | undefined | null | false> | T | undefined | null | false,
  timeoutMs = 8000,
): Promise<T> {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    const value = await check();
    if (value) return value as T;
    await new Promise((resolveSleep) => setTimeout(resolveSleep, 30));
  }
  throw new Error("condition did not become true before timeout");
}
