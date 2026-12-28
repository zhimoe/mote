import json
import os
import threading
from concurrent.futures import ThreadPoolExecutor
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from urllib.error import HTTPError
import secrets
import subprocess
import tempfile
import time
import unittest
from contextlib import contextmanager

from mote_sdk import MoteHTTPClient


@contextmanager
def serve(home):
    token = secrets.token_hex(24)
    env = dict(PATH=os.environ["PATH"], HOME=home, MOTE_DATA_DIR=home, MOTE_CONFIG_DIR=home, MOTE_SERVE_TOKEN=token)
    env["MOTE_DISABLE_RUNTIME_ENV"] = "1"
    env["DEEPSEEK_API_KEY"] = "local-fixture"
    args = [
        os.environ.get("MOTE_TEST_BIN", "mote"),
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
    ]
    with subprocess.Popen(
        args,
        env=env,
        stdin=subprocess.PIPE,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
    ) as proc:
        try:
            assert proc.stdout is not None
            ready_line = proc.stdout.readline().strip()
            if not ready_line:
                stderr_out = proc.stderr.read() if proc.stderr is not None else ""
                raise RuntimeError(f"server exited before ready: {stderr_out}")
            ready = json.loads(ready_line)
            if ready.get("type") != "ready" or not ready.get("url"):
                raise RuntimeError(f"unexpected ready payload: {ready_line}")
            client = MoteHTTPClient(ready["url"], token)
            yield client
        finally:
            if proc.stdin is not None:
                try:
                    proc.stdin.close()
                except OSError:
                    pass
            try:
                proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                proc.kill()


class TestHTTP(unittest.TestCase):
    def test_restart(self):
        with tempfile.TemporaryDirectory() as home:
            with serve(home) as api:
                sid = api.create_session("test")["id"]
                item = api.upload(sid, "测试 +.csv", b"first\x00")
                self.assertFalse(api.state(sid)["busy"])
            with serve(home) as api:
                self.assertEqual(api.artifacts(sid), [item])
                self.assertEqual(api.download(sid, item["id"]), b"first\x00")

    def test_duplicate_server(self):
        with tempfile.TemporaryDirectory() as home, serve(home):
            with self.assertRaisesRegex(RuntimeError, "server exited"):
                with serve(home):
                    self.fail("two workers serving the same workspace")

    def test_turns(self):
        with tempfile.TemporaryDirectory() as home, fixture(home), serve(home) as api:
            sessions = [api.create_session()["id"] for _ in range(2)]
            with ThreadPoolExecutor(2) as pool:
                runs = list(pool.map(lambda sid: api.run_turn(sid, "hello"), sessions))
            self.assertEqual([r["trace"]["session_id"] for r in runs], sessions)
            with self.assertRaises(HTTPError) as failure:
                api.run_turn(sessions[0], "fail")
            failure.exception.close()
            self.assertEqual(failure.exception.code, 500)

            for action in ("cancel", "deny", "approve"):
                sid = api.create_session()["id"]
                tid = api.run_turn(sid, "write", wait=False)["trace"]["turn_id"]
                pending = until(lambda: api.state(sid).get("pending_approvals"))
                if action == "cancel":
                    api.cancel(sid)
                else:
                    api.approve(pending[0]["payload"]["approval_id"], action == "approve")
                until(lambda: api.run_status(sid, tid)["status"] == "finished")
                self.assertEqual(Path(home, "out.txt").exists(), action == "approve")
                if action == "cancel":
                    self.assertEqual(api.run_status(sid, tid)["stop_reason"], "cancelled")


def until(check):
    deadline = time.monotonic() + 5
    while time.monotonic() < deadline:
        if value := check():
            return value
        time.sleep(0.03)
    raise TimeoutError("turn state did not change")


class Model(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_POST(self):
        request = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        messages = request.get("messages") or []
        last = messages[-1]
        content = last.get("content") or ""
        calls_ask = any(
            isinstance(m.get("tool_calls"), list)
            and any(c.get("function", {}).get("name") == "ask_question" for c in m["tool_calls"])
            for m in messages
        )
        calls_search = any(
            isinstance(m.get("tool_calls"), list)
            and any(c.get("function", {}).get("name") == "tool_search" for c in m["tool_calls"])
            for m in messages
        )
        if last.get("role") == "user" and content == "fail":
            self.send_error(400)
            return
        delta = {"content": "ok"}
        reason = "stop"
        if calls_ask and last.get("role") == "tool":
            delta = {"content": "answered"}
        elif last.get("role") == "tool" and calls_search and not calls_ask:
            reason = "tool_calls"
            delta = {
                "tool_calls": [
                    {
                        "index": 0,
                        "id": "call_ask",
                        "type": "function",
                        "function": {
                            "name": "ask_question",
                            "arguments": json.dumps({"question": "Pick a color", "options": ["red", "blue"]}),
                        },
                    }
                ]
            }
        elif last.get("role") == "user" and content == "ask":
            reason = "tool_calls"
            delta = {
                "tool_calls": [
                    {
                        "index": 0,
                        "id": "call_search",
                        "type": "function",
                        "function": {"name": "tool_search", "arguments": json.dumps({"query": "ask_question"})},
                    }
                ]
            }
        elif last.get("role") == "user" and content == "write":
            reason = "tool_calls"
            delta = {
                "tool_calls": [
                    {
                        "index": 0,
                        "id": "call_1",
                        "type": "function",
                        "function": {
                            "name": "write_file",
                            "arguments": json.dumps({"path": "out.txt", "content": "ok"}),
                        },
                    }
                ]
            }
        frame = {"choices": [{"delta": delta, "finish_reason": reason}]}
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        self.wfile.write(f"data: {json.dumps(frame)}\n\ndata: [DONE]\n\n".encode())


@contextmanager
def fixture(home):
    with ThreadingHTTPServer(("127.0.0.1", 0), Model) as server:
        url = f"http://127.0.0.1:{server.server_port}"
        Path(home, "config.json").write_text(
            json.dumps(
                {
                    "profiles": {"deepseek": {"base_url": url}},
                    "permissions": {"mode": "auto", "ask": ["write_file"]},
                }
            )
        )
        thread = threading.Thread(target=server.serve_forever)
        thread.start()
        try:
            yield
        finally:
            server.shutdown()
            thread.join()


class TestAsyncHTTP(unittest.IsolatedAsyncioTestCase):
    async def test_queue_approval_replay(self):
        import asyncio
        from contextlib import aclosing
        from importlib.util import find_spec
        from mote_sdk import AsyncMoteHTTPClient

        if not find_spec("httpx"):
            self.skipTest("install mote-sdk[async]")
        with tempfile.TemporaryDirectory() as home, fixture(home), serve(home) as sync:
            async with AsyncMoteHTTPClient(sync.base_url, sync.bearer_token) as api:
                sid = (await api.create_session())["id"]
                file = await api.upload(sid, "销售.csv", b"one")
                self.assertEqual(await api.download(sid, file["id"]), b"one")
                # Cursor zero is live-only. Establish a replay position before
                # the approval can arrive, even on a fast local provider.
                await api.run_turn(sid, "hello", wait=True)
                start = (await api.state(sid))["last_seq"]
                self.assertGreater(start, 0)
                await api.run_turn(sid, "write")
                async with aclosing(api.stream_events(sid, str(start))) as stream:
                    while True:
                        event = await asyncio.wait_for(anext(stream), 5)
                        if event["type"] == "approval_required":
                            break
                cursor = event["seq"]
                next_run = await api.run_turn(sid, "hello", queue_mode="enqueue", idempotency_key="q1")
                tid = next_run["trace"]["turn_id"]
                drop = await api.run_turn(sid, "drop", queue_mode="enqueue")
                self.assertTrue(await api.withdraw(sid, drop["trace"]["turn_id"]))
                self.assertEqual([i["id"] for i in (await api.queue(sid))["followup"]], [tid])
                await api.approve(event["payload"]["approval_id"], False)
                async with aclosing(api.stream_events(sid, str(cursor))) as stream:
                    while True:
                        event = await asyncio.wait_for(anext(stream), 5)
                        self.assertGreater(event["seq"], cursor)
                        if event["type"] == "done" and event["turn_id"] == tid:
                            break
                self.assertEqual((await api.run_status(sid, tid))["status"], "finished")
                self.assertFalse(Path(home, "out.txt").exists())

    async def test_async_run_streams_and_approves(self):
        from importlib.util import find_spec
        from mote_sdk import AsyncMoteHTTPClient

        if not find_spec("httpx"):
            self.skipTest("install mote-sdk[async]")
        with tempfile.TemporaryDirectory() as home, fixture(home), serve(home) as sync:
            async with AsyncMoteHTTPClient(sync.base_url, sync.bearer_token) as api:
                sid = (await api.create_session("async"))["id"]
                seen = []

                async def on_event(event):
                    seen.append(event["type"])

                result = await api.run(sid, "write", on_approval=lambda req: True, on_event=on_event)
                self.assertEqual(result.text, "ok")
                self.assertIn("done", seen)
                self.assertEqual(Path(home, "out.txt").read_text(), "ok")
                caps = await api.capabilities()
                self.assertEqual(caps["name"], "mote")
                self.assertIn("streaming", caps["features"])
                self.assertTrue(await api.readyz())
                self.assertEqual((await api.models(sid))["active"]["model"], "deepseek-flash")
                self.assertEqual((await api.rename_session(sid, "renamed"))["title"], "renamed")
                self.assertTrue((await api.export_session(sid))["content"])
                await api.delete_session(sid)


class TestStreaming(unittest.TestCase):
    def test_run_text_and_host_endpoints(self):
        with tempfile.TemporaryDirectory() as home, fixture(home), serve(home) as api:
            sid = api.create_session("stream")["id"]
            seen = []
            result = api.run(sid, "hello", on_event=seen.append)
            self.assertEqual(result.text, "ok")
            self.assertEqual(result.stop_reason, "stop")
            self.assertTrue(result.ok)
            self.assertEqual(result.session_id, sid)
            types = [event["type"] for event in result.events]
            self.assertIn("turn_start", types)
            self.assertIn("text_delta", types)
            self.assertIn("done", types)
            self.assertTrue(result.trace)
            self.assertEqual(result.trace["turn_id"], result.turn_id)

            caps = api.capabilities()
            self.assertEqual(caps["name"], "mote")
            self.assertIn("streaming", caps["features"])
            self.assertEqual(api.models(sid)["active"]["model"], "deepseek-flash")
            self.assertTrue(api.readyz())
            self.assertEqual(api.health()["status"], "ok")
            self.assertTrue(isinstance(api.skills(), list))
            self.assertTrue(isinstance(api.mcp_status(), list))
            self.assertTrue(isinstance(api.plugins(), list))
            self.assertTrue(isinstance(api.doctor(), dict))
            self.assertTrue(isinstance(api.reload(), dict))

            self.assertEqual(api.rename_session(sid, "renamed")["title"], "renamed")
            self.assertTrue(api.messages(sid)["messages"])
            self.assertTrue(api.traces(sid))
            self.assertGreaterEqual(api.usage(sid)["turns"], 1)
            self.assertIn("hello", api.export_session(sid)["content"])
            hits = api.search_sessions("hello")
            self.assertTrue(any(hit["session_id"] == sid for hit in hits))
            self.assertTrue(any(s["id"] == sid for s in api.list_sessions()))
            self.assertTrue(isinstance(api.list_agents(sid), list))
            self.assertTrue(isinstance(api.changes(sid), list))
            self.assertTrue(isinstance(api.diff(sid), dict))
            api.delete_session(sid)
            self.assertFalse(any(s["id"] == sid for s in api.list_sessions()))

    def test_run_approval_deny_and_ask_callbacks(self):
        with tempfile.TemporaryDirectory() as home, fixture(home), serve(home) as api:
            sid = api.create_session("allow")["id"]
            captured = {}

            def approve(req):
                captured.update(req)
                return {"approved": True, "always_allow": False, "reason": "ok"}

            result = api.run(sid, "write", on_approval=approve)
            self.assertEqual(captured.get("tool_name"), "write_file")
            self.assertEqual(captured.get("risk_level"), "write")
            self.assertEqual(captured.get("session_id"), sid)
            self.assertEqual(result.text, "ok")
            call = next(c for c in result.tool_calls if c["tool_name"] == "write_file")
            self.assertFalse(call.get("is_error"))
            self.assertEqual(Path(home, "out.txt").read_text(), "ok")

            os.remove(Path(home, "out.txt"))
            denied = api.create_session("deny")["id"]
            denied_result = api.run(denied, "write", on_approval=lambda req: False)
            denied_call = next(c for c in denied_result.tool_calls if c["tool_name"] == "write_file")
            self.assertTrue(denied_call.get("is_error"))
            self.assertFalse(Path(home, "out.txt").exists())

            asked = api.create_session("ask")["id"]
            question = {}

            def answer(req):
                question.update(req)
                return "blue"

            ask_result = api.run(asked, "ask", on_ask=answer)
            self.assertEqual(question.get("question"), "Pick a color")
            self.assertEqual(question.get("options"), ["red", "blue"])
            self.assertEqual(ask_result.text, "answered")

    def test_stream_events_reconnect_uses_last_event_id(self):
        import http.server

        headers_seen = []
        connections = []

        class Handler(http.server.BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass

            def do_GET(self):
                headers_seen.append(self.headers.get("Last-Event-ID"))
                connections.append(self.path)
                seq = len(connections)
                event = {
                    "seq": seq,
                    "session_id": "s1",
                    "timestamp": "2026-12-16T00:00:00Z",
                    "type": "text_delta" if seq == 1 else "done",
                    "payload": {"text": "a"} if seq == 1 else {"stop_reason": "stop"},
                }
                self.send_response(200)
                self.send_header("Content-Type", "text/event-stream")
                self.end_headers()
                self.wfile.write(f"id: {seq}\nevent: {event['type']}\ndata: {json.dumps(event)}\n\n".encode())
                self.wfile.flush()

        with http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler) as server:
            thread = threading.Thread(target=server.serve_forever)
            thread.start()
            try:
                api = MoteHTTPClient(f"http://127.0.0.1:{server.server_port}", "secret")
                events = []
                for event in api.stream_events(
                    "s1", "0", reconnect=True, max_attempts=2, base_delay=0.01, max_delay=0.02
                ):
                    events.append(event)
                    if event["type"] == "done":
                        break
                self.assertEqual([e["seq"] for e in events], [1, 2])
                self.assertEqual(headers_seen, ["0", "1"])
            finally:
                server.shutdown()
                thread.join()
