import os
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

from mote_sdk import MoteRPCError, MoteSubprocessClient, MoteTimeoutError, __version__
from mote_sdk._sse import iter_sse
from mote_sdk._stream import collect_terminal_result
from test_http import fixture


class TestMoteSubprocessSDK(unittest.TestCase):
    def test_rpc_initialize_session_and_doctor(self) -> None:
        binary = os.environ.get("MOTE_TEST_BIN", "mote")
        with MoteSubprocessClient(binary=binary, extra_args=["--no-session", "--no-mcp"]) as client:
            info = client.initialize()
            self.assertEqual(info["name"], "mote")
            self.assertEqual(info["version"], __version__)

            sess = client.create_session("python-sdk-test")
            self.assertTrue(sess["id"])

            doc = client.doctor()
            self.assertGreater(doc["active_tools"], 0)
            self.assertIsInstance(client.audit_list(sess["id"]), list)

    def test_rpc_streaming_approvals_and_endpoints(self):
        binary = os.environ.get("MOTE_TEST_BIN", "mote")
        with tempfile.TemporaryDirectory() as home, fixture(home):
            env = {
                "PATH": os.environ.get("PATH", ""),
                "HOME": home,
                "MOTE_DATA_DIR": home,
                "MOTE_CONFIG_DIR": home,
                "MOTE_DISABLE_RUNTIME_ENV": "1",
                "DEEPSEEK_API_KEY": "local-fixture",
            }
            with patch.dict(os.environ, env):
                args = [
                    "--workspace",
                    home,
                    "--provider",
                    "deepseek",
                    "--model",
                    "deepseek-flash",
                    "--no-mcp",
                ]
                with MoteSubprocessClient(binary=binary, extra_args=args) as rpc:
                    caps = rpc.capabilities()
                    self.assertEqual(caps["name"], "mote")
                    self.assertIn("audit.stream", caps["features"])
                    models = rpc.models_list()
                    self.assertEqual(models["active"]["model"], "deepseek-flash")
                    sid = rpc.create_session("rpc-test")["id"]
                    self.assertTrue(any(s["id"] == sid for s in rpc.list_sessions()))
                    self.assertEqual(rpc.rename_session(sid, "renamed")["title"], "renamed")
                    self.assertEqual(rpc.set_mode(sid, "auto"), "auto")
                    self.assertTrue(rpc.set_effort(sid, "low"))
                    events = []
                    result = rpc.run_turn(sid, "hello", on_event=events.append)
                    self.assertEqual(result["session_id"], sid)
                    self.assertTrue(result["trace"]["stop_reason"])
                    self.assertTrue(any(e["type"] == "text_delta" and e["payload"].get("text") == "ok" for e in events))
                    self.assertTrue(rpc.history(sid)["messages"])
                    self.assertFalse(rpc.state(sid)["busy"])
                    self.assertGreaterEqual(rpc.session_usage(sid)["turns"], 1)
                    self.assertIn("hello", rpc.export_session(sid)["content"])
                    self.assertIsInstance(rpc.audit_list(sid), list)
                    self.assertIsInstance(rpc.queue_list(sid), dict)
                    self.assertTrue(rpc.delete_session(sid))
                    self.assertFalse(any(s["id"] == sid for s in rpc.list_sessions()))

                    allow_sid = rpc.create_session("allow")["id"]
                    approval = {}
                    allow_events = []

                    def approve(req):
                        approval.update(req)
                        return {"approved": True}

                    rpc.run_turn(allow_sid, "write", on_event=allow_events.append, on_approval=approve)
                    self.assertEqual(approval.get("tool_name"), "write_file")
                    self.assertTrue(any(e["type"] == "tool_call_result" for e in allow_events))
                    self.assertEqual(Path(home, "out.txt").read_text(), "ok")

                    os.remove(Path(home, "out.txt"))
                    deny_sid = rpc.create_session("deny")["id"]
                    rpc.run_turn(deny_sid, "write", on_approval=lambda req: False)
                    self.assertFalse(Path(home, "out.txt").exists())

                    ask_sid = rpc.create_session("ask")["id"]
                    question = {}
                    ask_events = []

                    def ask(req):
                        question.update(req)
                        return "blue"

                    rpc.run_turn(ask_sid, "ask", on_event=ask_events.append, on_ask=ask)
                    self.assertEqual(question.get("question"), "Pick a color")
                    self.assertTrue(
                        any(e["type"] == "text_delta" and e["payload"].get("text") == "answered" for e in ask_events)
                    )

    def test_rpc_error_is_typed(self):
        binary = os.environ.get("MOTE_TEST_BIN", "mote")
        with MoteSubprocessClient(binary=binary, extra_args=["--no-session", "--no-mcp"]) as rpc:
            with self.assertRaises(MoteRPCError) as caught:
                rpc.call("does.not.exist")
            self.assertEqual(caught.exception.rpc_code, -32000)

    def test_rpc_callback_exception_does_not_terminate_child(self) -> None:
        binary = os.environ.get("MOTE_TEST_BIN", "mote")
        with tempfile.TemporaryDirectory() as home, fixture(home):
            env = {
                "PATH": os.environ.get("PATH", ""),
                "HOME": home,
                "MOTE_DATA_DIR": home,
                "MOTE_CONFIG_DIR": home,
                "MOTE_DISABLE_RUNTIME_ENV": "1",
                "DEEPSEEK_API_KEY": "local-fixture",
            }
            with patch.dict(os.environ, env):
                args = ["--workspace", home, "--provider", "deepseek", "--model", "deepseek-flash", "--no-mcp"]
                with MoteSubprocessClient(binary=binary, extra_args=args) as rpc:
                    sid = rpc.create_session("cb-safe")["id"]

                    def bad_cb(_ev):
                        raise RuntimeError("boom in user callback")

                    res = rpc.run_turn(sid, "hello", on_event=bad_cb)
                    self.assertEqual(res["session_id"], sid)
                    # Subprocess remains alive for subsequent RPC calls.
                    self.assertGreater(rpc.doctor()["active_tools"], 0)

    def test_terminal_result_stops_at_turn_user_boundary_and_sse_deadline(self) -> None:
        class _FakeAdapter:
            def get_traces(self, _sid: str):
                return [{"turn_id": "t2", "stop_reason": "cancelled", "steps": 1}]

            def get_messages(self, _sid: str):
                return {
                    "messages": [
                        {"role": "user", "content": "turn 1"},
                        {"role": "assistant", "content": "stale turn 1 answer"},
                        {"role": "user", "content": "turn 2"},
                    ]
                }

        res = collect_terminal_result(_FakeAdapter(), "s1", "t2", {"status": "finished", "stop_reason": "cancelled"})  # type: ignore[arg-type]
        self.assertEqual(res.text, "")
        self.assertEqual(res.stop_reason, "cancelled")

        with self.assertRaises(MoteTimeoutError):
            list(iter_sse([": ping\n", "\n"], deadline=0.0))


if __name__ == "__main__":
    unittest.main()
