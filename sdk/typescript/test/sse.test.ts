import { test } from "node:test";
import assert from "node:assert/strict";
import { parseSSE, type SSEMessage } from "../src/sse.js";

function streamFrom(chunks: Uint8Array[]): ReadableStream<Uint8Array> {
  return new ReadableStream<Uint8Array>({
    start(controller) {
      for (const chunk of chunks) controller.enqueue(chunk);
      controller.close();
    },
  });
}

async function collect(stream: ReadableStream<Uint8Array>, signal?: AbortSignal): Promise<SSEMessage[]> {
  const out: SSEMessage[] = [];
  for await (const message of parseSSE(stream, signal)) out.push(message);
  return out;
}

void test("parses events, comments, multiline data, ids, and retries", async () => {
  const encoder = new TextEncoder();
  const payload = [
    ": heartbeat\n\n",
    'id: 1\nevent: text_delta\ndata: {"text":"hi"}\n\n',
    "id: 2\ndata: line one\ndata: line two\nretry: 1500\n\n",
    "event: done\ndata: {}\n\n",
  ].join("");
  const messages = await collect(streamFrom([encoder.encode(payload)]));
  assert.deepEqual(messages, [
    { id: "1", event: "text_delta", data: '{"text":"hi"}', retry: undefined },
    { id: "2", event: undefined, data: "line one\nline two", retry: 1500 },
    { id: "2", event: "done", data: "{}", retry: 1500 },
  ]);
});

void test("reassembles frames split across chunks and multibyte characters", async () => {
  const encoder = new TextEncoder();
  const text = 'id: 7\nevent: text_delta\ndata: {"text":"你好，世界"}\r\n\r\n';
  const bytes = encoder.encode(text);
  const chunks: Uint8Array[] = [];
  // Split inside the multibyte sequence and inside the field prefix.
  for (let index = 0; index < bytes.length; index += 3) {
    chunks.push(bytes.slice(index, index + 3));
  }
  const messages = await collect(streamFrom(chunks));
  assert.equal(messages.length, 1);
  assert.equal(messages[0]?.id, "7");
  assert.equal(messages[0]?.event, "text_delta");
  assert.deepEqual(JSON.parse(messages[0]!.data), { text: "你好，世界" });
});

void test("flushes a trailing frame without a final blank line", async () => {
  const encoder = new TextEncoder();
  const messages = await collect(streamFrom([encoder.encode("data: tail")]));
  assert.equal(messages.length, 1);
  assert.equal(messages[0]?.data, "tail");
});

void test("stops when the abort signal fires", async () => {
  // 1. Pre-aborted signal rejects immediately.
  const preAborted = new AbortController();
  preAborted.abort(new Error("pre-stop"));
  await assert.rejects(async () => {
    await collect(streamFrom([new TextEncoder().encode("data: x\n\n")]), preAborted.signal);
  }, /pre-stop/);

  // 2. In-flight abort while awaiting reader.read() on an open idle stream must wake up and reject.
  const inFlight = new AbortController();
  const openStream = new ReadableStream<Uint8Array>({
    start(controller) {
      controller.enqueue(new TextEncoder().encode("data: first\n\n"));
      // Intentionally keep stream open so second reader.read() suspends.
    },
  });
  const seen: SSEMessage[] = [];
  await assert.rejects(async () => {
    for await (const msg of parseSSE(openStream, inFlight.signal)) {
      seen.push(msg);
      setTimeout(() => inFlight.abort(new Error("in-flight-stop")), 10);
    }
  }, /in-flight-stop/);
  assert.equal(seen.length, 1);
  assert.equal(seen[0]?.data, "first");
});
