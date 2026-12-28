from __future__ import annotations

import json
import socket
import subprocess
import threading
import time
import urllib.error
import urllib.request
from typing import Any, Callable, Iterator
from urllib.parse import quote, urlencode

from ._sse import iter_sse
from ._stream import (
    ApprovalDecision,
    TurnResult,
    normalize_approval,
    run_streamed_turn,
)
from .errors import (
    MoteProcessError,
    MoteRPCError,
    MoteStreamError,
    MoteTimeoutError,
    convert_http_error,
)

__all__ = ["ApprovalDecision", "MoteHTTPClient", "MoteSubprocessClient"]


def _session_path(session_id: str, action: str = "") -> str:
    base = f"/api/v1/sessions/{quote(session_id, safe='')}"
    return f"{base}/{action}" if action else base


class _HTTPStreamAdapter:
    def __init__(self, client: "MoteHTTPClient") -> None:
        self.client = client

    def get_state(self, session_id: str) -> dict[str, Any]:
        return self.client.state(session_id)

    def start_prompt(self, session_id: str, prompt: str, options: dict[str, Any]) -> dict[str, Any]:
        return self.client.run_turn(
            session_id,
            prompt,
            wait=bool(options.get("wait", False)),
            output_schema=options.get("output_schema"),
            idempotency_key=str(options.get("idempotency_key") or ""),
            images=options.get("images"),
            queue_mode=str(options.get("queue_mode") or "reject"),
            request_id=str(options.get("request_id") or ""),
        )

    def stream_events(
        self,
        session_id: str,
        last_event_id: str = "",
        *,
        reconnect: bool = False,
        timeout: float | None = None,
    ) -> Iterator[dict[str, Any]]:
        return self.client.stream_events(session_id, last_event_id, reconnect=reconnect, timeout=timeout)

    def approve(self, approval_id: str, decision: dict[str, Any]) -> Any:
        return self.client.approve(approval_id, decision)

    def answer(self, ask_id: str, response: dict[str, Any]) -> Any:
        return self.client.answer(ask_id, response)

    def get_run(self, session_id: str, turn_id: str) -> dict[str, Any]:
        return self.client.run_status(session_id, turn_id)

    def get_traces(self, session_id: str) -> list[dict[str, Any]]:
        return self.client.traces(session_id)

    def get_messages(self, session_id: str) -> dict[str, Any] | None:
        return self.client.messages(session_id)

    def cancel(self, session_id: str) -> Any:
        return self.client.cancel(session_id)


class MoteHTTPClient:
    """Connects Python web apps (FastAPI / Flask / Django) to `mote serve` over HTTP + SSE."""

    def __init__(
        self,
        base_url: str = "http://127.0.0.1:4096",
        bearer_token: str = "",
        *,
        timeout: float = 600.0,
        headers: dict[str, str] | None = None,
    ) -> None:
        self.base_url = base_url.rstrip("/")
        self.bearer_token = bearer_token
        self.timeout = timeout
        self.extra_headers = dict(headers or {})

    def __enter__(self) -> "MoteHTTPClient":
        return self

    def __exit__(self, *_: Any) -> None:
        self.close()

    def close(self) -> None:
        """The synchronous HTTP client keeps no persistent connection."""

    def _headers(self, *, accept: str = "application/json") -> dict[str, str]:
        h = {"Content-Type": "application/json", "Accept": accept, **self.extra_headers}
        if self.bearer_token:
            h["Authorization"] = f"Bearer {self.bearer_token}"
        return h

    def _request(
        self,
        method: str,
        path: str,
        body: dict[str, Any] | None = None,
        *,
        query: dict[str, Any] | None = None,
        data: bytes | None = None,
        content_type: str = "application/json",
        raw: bool = False,
        idempotency_key: str = "",
        request_id: str = "",
        headers: dict[str, str] | None = None,
        timeout: float | None = None,
    ) -> Any:
        url = f"{self.base_url}{path}"
        if query:
            params = [(k, str(v)) for k, v in query.items() if v is not None]
            if params:
                url += "?" + urlencode(params)
        request_headers = self._headers(accept="*/*" if raw else "application/json")
        if headers:
            request_headers.update(headers)
        if idempotency_key:
            request_headers["Idempotency-Key"] = idempotency_key
        if request_id:
            request_headers["X-Request-ID"] = request_id
        payload: bytes | None = None
        if body is not None:
            payload = json.dumps(body).encode("utf-8")
        elif data is not None:
            payload = data
            request_headers["Content-Type"] = content_type
        req = urllib.request.Request(url, data=payload, headers=request_headers, method=method)
        try:
            with urllib.request.urlopen(req, timeout=self.timeout if timeout is None else timeout) as resp:
                if raw:
                    return resp.read()
                content = resp.read().decode("utf-8")
                if not content:
                    return None
                return json.loads(content)
        except urllib.error.HTTPError as exc:
            raise convert_http_error(exc) from None

    # ------------------------------------------------------------------
    # Health, capabilities, models, diagnostics
    # ------------------------------------------------------------------

    def health(self) -> dict[str, Any]:
        return self._request("GET", "/health")

    def readyz(self) -> bool:
        try:
            with urllib.request.urlopen(
                urllib.request.Request(f"{self.base_url}/readyz", method="GET"),
                timeout=self.timeout,
            ) as resp:
                return 200 <= resp.status < 300
        except Exception:
            return False

    def capabilities(self) -> dict[str, Any]:
        return self._request("GET", "/api/v1/capabilities")

    def models(self, session_id: str = "") -> dict[str, Any]:
        return self._request("GET", "/api/v1/models", query={"session_id": session_id or None})

    def skills(self) -> list[dict[str, Any]]:
        return self._request("GET", "/api/v1/skills").get("skills") or []

    def mcp_status(self) -> list[dict[str, Any]]:
        return self._request("GET", "/api/v1/mcp").get("servers") or []

    def plugins(self) -> list[dict[str, Any]]:
        return self._request("GET", "/api/v1/plugins").get("plugins") or []

    def doctor(self) -> dict[str, Any]:
        return self._request("GET", "/api/v1/doctor")

    def audit(self, session_id: str = "", limit: int = 50) -> list[dict[str, Any]]:
        query: dict[str, Any] = {"limit": limit}
        if session_id:
            query["session_id"] = session_id
        return self._request("GET", "/api/v1/audit", query=query).get("audit_events") or []

    def reload(self) -> dict[str, Any]:
        return self._request("POST", "/api/v1/reload", {"session_id": ""})

    def switch_model(self, session_id: str, provider: str, model: str) -> dict[str, Any]:
        return self._request(
            "POST",
            "/api/v1/model",
            {"session_id": session_id, "provider": provider, "model": model},
        )

    def set_mode(self, session_id: str, mode: str) -> str:
        result = self._request("POST", "/api/v1/mode", {"session_id": session_id, "mode": mode})
        return str(result.get("mode", ""))

    def set_effort(self, session_id: str, level: str) -> str:
        result = self._request("POST", _session_path(session_id, "effort"), {"level": level})
        return str(result.get("level", ""))

    # ------------------------------------------------------------------
    # Sessions
    # ------------------------------------------------------------------

    def create_session(self, title: str = "", *, id: str = "") -> dict[str, Any]:
        body: dict[str, Any] = {"title": title}
        if id:
            body["id"] = id
        return self._request("POST", "/api/v1/sessions", body)

    def list_sessions(self) -> list[dict[str, Any]]:
        return self._request("GET", "/api/v1/sessions").get("sessions") or []

    def delete_session(self, session_id: str, *, purge_files: bool = False) -> None:
        query = {"purge_files": "true"} if purge_files else None
        self._request("DELETE", _session_path(session_id), query=query)

    def rename_session(self, session_id: str, title: str) -> dict[str, Any]:
        result = self._request("POST", _session_path(session_id, "rename"), {"title": title})
        return result.get("session") or result

    def state(self, session_id: str) -> dict[str, Any]:
        return self._request("GET", _session_path(session_id, "state"))

    def messages(self, session_id: str) -> dict[str, Any]:
        return self._request("GET", _session_path(session_id, "messages"))

    def traces(self, session_id: str) -> list[dict[str, Any]]:
        return self._request("GET", _session_path(session_id, "traces")).get("traces") or []

    def usage(self, session_id: str) -> dict[str, Any]:
        return self._request("GET", _session_path(session_id, "usage"))

    def search_sessions(self, query: str, limit: int = 0) -> list[dict[str, Any]]:
        params: dict[str, Any] = {"q": query}
        if limit > 0:
            params["limit"] = limit
        return self._request("GET", "/api/v1/sessions/search", query=params).get("hits") or []

    def changes(self, session_id: str, message_id: str = "") -> list[dict[str, Any]]:
        query = {"message_id": message_id} if message_id else None
        return self._request("GET", _session_path(session_id, "changes"), query=query).get("changes") or []

    def diff(self, session_id: str, message_id: str = "", max_preview_bytes: int = 0) -> dict[str, Any]:
        query: dict[str, Any] = {}
        if message_id:
            query["message_id"] = message_id
        if max_preview_bytes > 0:
            query["max_preview_bytes"] = max_preview_bytes
        return self._request("GET", _session_path(session_id, "diff"), query=query or None)

    def preview_rewind(self, session_id: str, message_id: str) -> dict[str, Any]:
        return self._request("POST", _session_path(session_id, "rewind/preview"), {"message_id": message_id})

    def export_session(self, session_id: str, format: str = "markdown") -> dict[str, Any]:
        return self._request("GET", _session_path(session_id, "export"), query={"format": format})

    def fork(self, session_id: str, message_id: str = "", title: str = "") -> dict[str, Any]:
        return self._request(
            "POST",
            _session_path(session_id, "fork"),
            {"message_id": message_id, "title": title},
        )

    def rewind(self, session_id: str, message_id: str) -> dict[str, Any]:
        return self._request("POST", _session_path(session_id, "rewind"), {"message_id": message_id})

    def start_goal(
        self,
        session_id: str,
        goal: str,
        verify: str = "",
        max_cycles: int = 8,
        *,
        max_cost_usd: float = 0.0,
    ) -> dict[str, Any]:
        payload: dict[str, Any] = {"goal": goal, "verify": verify, "max_cycles": max_cycles}
        if max_cost_usd > 0:
            payload["max_cost_usd"] = max_cost_usd
        return self._request("POST", _session_path(session_id, "goal"), payload)

    def goal_status(self, session_id: str) -> dict[str, Any]:
        return self._request("GET", _session_path(session_id, "goal"))

    def stop_goal(self, session_id: str) -> dict[str, Any]:
        return self._request("POST", _session_path(session_id, "goal/stop"), {})

    def compact(self, session_id: str) -> dict[str, Any]:
        return self._request("POST", _session_path(session_id, "compact"), {})

    # ------------------------------------------------------------------
    # Turns, queues, interactions
    # ------------------------------------------------------------------

    def run_turn(
        self,
        session_id: str,
        prompt: str,
        wait: bool = True,
        output_schema: dict[str, Any] | None = None,
        *,
        idempotency_key: str = "",
        images: list[dict[str, Any]] | None = None,
        queue_mode: str = "reject",
        request_id: str = "",
    ) -> dict[str, Any]:
        body: dict[str, Any] = {
            "prompt": prompt,
            "wait": wait,
            "output_schema": output_schema,
            "queue_mode": queue_mode,
        }
        if images:
            body["images"] = images
        return self._request(
            "POST",
            _session_path(session_id, "prompt"),
            body,
            idempotency_key=idempotency_key,
            request_id=request_id,
        )

    def run(
        self,
        session_id: str,
        prompt: str,
        *,
        on_event: Callable[[dict[str, Any]], Any] | None = None,
        on_approval: Callable[[dict[str, Any]], Any] | None = None,
        on_ask: Callable[[dict[str, Any]], Any] | None = None,
        output_schema: Any = None,
        images: list[dict[str, Any]] | None = None,
        idempotency_key: str = "",
        request_id: str = "",
        queue_mode: str = "reject",
        timeout: float | None = 600.0,
        reconnect: bool = True,
    ) -> TurnResult:
        """Stream one turn, auto-answer approvals/asks, and return a TurnResult.

        Example::

            result = client.run(sid, "Fix the failing test", on_approval=lambda req: req["risk_level"] == "read")
            print(result.text, result.stop_reason, result.tool_calls)
        """
        return run_streamed_turn(
            _HTTPStreamAdapter(self),
            session_id,
            prompt,
            on_event=on_event,
            on_approval=on_approval,
            on_ask=on_ask,
            output_schema=output_schema,
            images=images,
            idempotency_key=idempotency_key,
            request_id=request_id,
            queue_mode=queue_mode,
            timeout=timeout,
            reconnect=reconnect,
        )

    def steer(self, session_id: str, instruction: str) -> dict[str, Any]:
        return self._request("POST", _session_path(session_id, "steer"), {"instruction": instruction})

    def cancel(self, session_id: str) -> dict[str, Any]:
        return self._request("POST", _session_path(session_id, "cancel"), {})

    def run_status(self, session_id: str, turn_id: str) -> dict[str, Any]:
        return self._request("GET", _session_path(session_id, "runs/" + quote(turn_id, safe="")))

    def wait_for_turn(
        self, session_id: str, turn_id: str, timeout: float = 600.0, poll_interval: float = 0.2
    ) -> dict[str, Any]:
        deadline = time.monotonic() + timeout
        while True:
            run = self.run_status(session_id, turn_id)
            if run.get("status") in ("finished", "interrupted"):
                return run
            if time.monotonic() >= deadline:
                raise MoteTimeoutError(f"turn {turn_id} did not finish within {timeout}s (status: {run.get('status')})")
            time.sleep(poll_interval)

    def retry(self, session_id: str, turn_id: str, idempotency_key: str) -> dict[str, Any]:
        return self._request(
            "POST",
            _session_path(session_id, "runs/" + quote(turn_id, safe="") + "/retry"),
            {},
            idempotency_key=idempotency_key,
        )

    def queue(self, session_id: str) -> dict[str, Any]:
        data = self._request("GET", _session_path(session_id, "queue"))
        return {
            "revision": data["revision"],
            "steering": data.get("steering") or [],
            "followup": data.get("followup") or [],
        }

    def update_queue_item(
        self,
        session_id: str,
        item_id: str,
        *,
        text: str | None = None,
        images: list[dict[str, Any]] | None = None,
        expected_revision: int | None = None,
    ) -> dict[str, Any]:
        body: dict[str, Any] = {}
        if text is not None:
            body["text"] = text
        if images is not None:
            body["images"] = images
        if expected_revision is not None:
            body["expected_revision"] = expected_revision
        return self._request(
            "PATCH",
            _session_path(session_id, "queue/" + quote(item_id, safe="")),
            body,
        )

    def withdraw(self, session_id: str, item_id: str) -> bool:
        path = _session_path(session_id, "queue/" + quote(item_id, safe=""))
        return bool(self._request("DELETE", path).get("removed"))

    def clear_queue(self, session_id: str) -> dict[str, Any]:
        return self._request("POST", _session_path(session_id, "queue/clear"), {})

    def followup(self, session_id: str, prompt: str, images: list[dict[str, Any]] | None = None) -> dict[str, Any]:
        """Deprecated. Use HTTP run_turn with queue_mode="enqueue" to continue after cancellation."""
        body: dict[str, Any] = {"prompt": prompt}
        if images:
            body["images"] = images
        return self._request("POST", _session_path(session_id, "followup"), body)

    def approve(
        self,
        approval_id: str,
        approved: bool | dict[str, Any],
        always_allow: bool = False,
        reason: str = "",
    ) -> dict[str, Any]:
        if isinstance(approved, dict):
            decision = {
                "approved": bool(approved.get("approved", False)),
                "always_allow": bool(approved.get("always_allow", False)),
                "reason": str(approved.get("reason", "")),
            }
        else:
            decision = {
                "approved": bool(approved),
                "always_allow": bool(always_allow),
                "reason": reason,
            }
        return self._request("POST", f"/api/v1/approvals/{quote(approval_id, safe='')}", decision)

    def answer(self, ask_id: str, answer: str | dict[str, Any]) -> dict[str, Any]:
        body = {"answer": answer} if isinstance(answer, str) else dict(answer)
        return self._request("POST", f"/api/v1/asks/{quote(ask_id, safe='')}", body)

    # ------------------------------------------------------------------
    # Subagents
    # ------------------------------------------------------------------

    def list_agents(self, session_id: str) -> list[dict[str, Any]]:
        return self._request("GET", _session_path(session_id, "agents")).get("agents") or []

    def agent_report(self, session_id: str, agent_id: str) -> dict[str, Any]:
        return self._request("GET", _session_path(session_id, "agents/" + quote(agent_id, safe="")))

    def steer_agent(self, session_id: str, agent_id: str, instruction: str) -> dict[str, Any]:
        return self._request(
            "POST",
            _session_path(session_id, "agents/" + quote(agent_id, safe="") + "/steer"),
            {"instruction": instruction},
        )

    def stop_agent(self, session_id: str, agent_id: str) -> bool:
        result = self._request(
            "POST",
            _session_path(session_id, "agents/" + quote(agent_id, safe="") + "/stop"),
            {},
        )
        return bool(result.get("stopped"))

    # ------------------------------------------------------------------
    # Files, uploads, artifacts
    # ------------------------------------------------------------------

    def upload(self, session_id: str, name: str, content: bytes) -> dict[str, Any]:
        return self._request(
            "POST",
            _session_path(session_id, "uploads") + "?" + urlencode({"name": name}),
            data=content,
            content_type="application/octet-stream",
        )

    def register_input(self, session_id: str, path: str, sha256: str) -> dict[str, Any]:
        return self._request("POST", _session_path(session_id, "uploads/register"), {"path": path, "sha256": sha256})

    def artifacts(self, session_id: str) -> list[dict[str, Any]]:
        return self._request("GET", _session_path(session_id, "artifacts"))["artifacts"]

    def download(self, session_id: str, artifact_id: str) -> bytes:
        return self._request(
            "GET",
            _session_path(session_id, "artifacts/" + quote(artifact_id, safe="")),
            raw=True,
        )

    # ------------------------------------------------------------------
    # Event streaming
    # ------------------------------------------------------------------

    def stream_events(
        self,
        session_id: str,
        last_event_id: str = "",
        *,
        reconnect: bool = False,
        max_attempts: int = 5,
        base_delay: float = 0.25,
        max_delay: float = 5.0,
        on_reconnect: Callable[[dict[str, Any]], None] | None = None,
        timeout: float | None = None,
    ) -> Iterator[dict[str, Any]]:
        """Yield session events over SSE.

        Passing ``last_event_id`` resumes after that sequence number. With
        ``reconnect=True`` transport errors and early stream ends retry with
        exponential backoff and ``Last-Event-ID``. Breaking out of iteration
        closes the underlying response.
        """
        cursor = str(last_event_id) if last_event_id not in ("", None) else ""
        attempts = 0
        total_timeout = self.timeout if timeout is None else timeout
        deadline = (time.monotonic() + total_timeout) if total_timeout is not None else None
        while True:
            if deadline is not None:
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    raise MoteTimeoutError("event stream timed out")
                read_timeout: float | None = remaining
            else:
                read_timeout = None
            url = f"{self.base_url}{_session_path(session_id, 'events')}"
            headers = self._headers(accept="text/event-stream")
            headers["Accept"] = "text/event-stream"
            headers.pop("Content-Type", None)
            if cursor:
                headers["Last-Event-ID"] = cursor
            error: Exception | None = None
            try:
                req = urllib.request.Request(url, headers=headers, method="GET")
                with urllib.request.urlopen(req, timeout=read_timeout) as resp:
                    for message in iter_sse(resp, deadline=deadline):
                        if message.event == "resync_required":
                            raise MoteStreamError(
                                "event cursor is too old; fetch session state and resume from last_seq",
                                code="resync_required",
                                resync_required=True,
                            )
                        if not message.data:
                            continue
                        try:
                            event = json.loads(message.data)
                        except json.JSONDecodeError as exc:
                            raise MoteStreamError("invalid JSON in event stream") from exc
                        if event.get("type") == "resync_required":
                            raise MoteStreamError(
                                "event cursor is too old; fetch session state and resume from last_seq",
                                code="resync_required",
                                resync_required=True,
                            )
                        seq = event.get("seq")
                        if isinstance(seq, int):
                            cursor = str(seq)
                        elif message.id is not None:
                            cursor = message.id
                        attempts = 0
                        yield event
                if not reconnect:
                    return
                error = MoteStreamError("event stream ended; reconnecting")
            except urllib.error.HTTPError as exc:
                converted = convert_http_error(exc)
                if converted.code < 500 or not reconnect:
                    raise converted from None
                error = converted
            except MoteStreamError:
                raise
            except MoteTimeoutError:
                if deadline is not None and time.monotonic() >= deadline:
                    raise
                if not reconnect:
                    raise
                error = MoteTimeoutError("event stream timed out")
            except (urllib.error.URLError, TimeoutError, socket.timeout, OSError) as exc:
                if not reconnect:
                    raise
                error = exc
            attempts += 1
            if attempts > max_attempts:
                if error is not None:
                    raise error
                return
            delay = min(max_delay, base_delay * (2 ** (attempts - 1)))
            if on_reconnect is not None:
                on_reconnect(
                    {
                        "attempt": attempts,
                        "delay": delay,
                        "last_event_id": cursor,
                        "error": error,
                    }
                )
            time.sleep(delay)


class MoteSubprocessClient:
    """Drives `mote rpc` over bidirectional JSON-RPC 2.0 stdio.

    Ideal for embedding Mote directly inside Python business agents, scripts,
    or worker processes with custom Python `on_approval` and `on_ask` callbacks.
    """

    def __init__(
        self,
        binary: str = "mote",
        extra_args: list[str] | None = None,
        cwd: str | None = None,
        on_approval: Callable[[dict[str, Any]], Any] | None = None,
        on_ask: Callable[[dict[str, Any]], Any] | None = None,
    ) -> None:
        cmd = [binary, "rpc", *(extra_args or [])]
        self._proc = subprocess.Popen(
            cmd,
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=None,
            cwd=cwd,
            text=True,
            encoding="utf-8",
            errors="replace",
            bufsize=1,
        )
        self._on_approval = on_approval
        self._on_ask = on_ask
        self._lock = threading.Lock()
        self._next_id = 0
        self._stopped = False
        self._pending: dict[str, tuple[threading.Event, dict[str, Any]]] = {}
        self._event_callbacks: list[Callable[[dict[str, Any]], None]] = []
        self._session_callbacks: dict[str, tuple[Any, Any]] = {}
        self._callback_lock = threading.Lock()
        self._reader = threading.Thread(target=self._read_loop, daemon=True)
        self._reader.start()

    def _send(self, payload: dict[str, Any]) -> None:
        frame = dict(payload)
        frame["jsonrpc"] = "2.0"
        line = json.dumps(frame) + "\n"
        with self._lock:
            if self._proc.stdin is None:
                raise MoteProcessError("mote rpc process stdin is closed")
            try:
                self._proc.stdin.write(line)
                self._proc.stdin.flush()
            except OSError as exc:
                raise MoteProcessError(f"failed to write to mote rpc process: {exc}") from exc

    def _callbacks_for(
        self, session_id: str
    ) -> tuple[Callable[[dict[str, Any]], Any] | None, Callable[[dict[str, Any]], Any] | None]:
        with self._callback_lock:
            override = self._session_callbacks.get(session_id)
        if override is not None:
            return override
        return self._on_approval, self._on_ask

    def _read_loop(self) -> None:
        reason = "mote rpc process closed its output"
        try:
            self._read_messages()
        except Exception as exc:
            reason = f"mote rpc reader stopped ({type(exc).__name__})"
            if self._proc.poll() is None:
                self._proc.terminate()
        finally:
            with self._lock:
                self._stopped = True
                for ev, holder in self._pending.values():
                    holder["error"] = {"message": reason}
                    ev.set()
                self._pending.clear()

    def _read_messages(self) -> None:
        assert self._proc.stdout is not None
        for raw in self._proc.stdout:
            raw = raw.strip()
            if not raw:
                continue
            try:
                msg = json.loads(raw)
            except json.JSONDecodeError:
                continue

            if msg.get("method") == "event":
                ev = (msg.get("params") or {}).get("event", {})
                with self._callback_lock:
                    callbacks = list(self._event_callbacks)
                for cb in callbacks:
                    try:
                        cb(ev)
                    except Exception:
                        pass
                continue

            # Server -> Client callback: approval.request
            if msg.get("method") == "approval.request" and "id" in msg:
                params = msg.get("params") or {}
                on_approval, _ = self._callbacks_for(str(params.get("session_id") or ""))
                dec = {"approved": False, "always_allow": False, "reason": "no approval callback registered"}
                if on_approval is not None:
                    try:
                        dec = normalize_approval(on_approval(params))
                    except Exception as exc:
                        dec = {"approved": False, "always_allow": False, "reason": f"approval handler failed: {exc}"}
                self._send(
                    {
                        "id": msg["id"],
                        "result": {
                            "approved": bool(dec.get("approved", False)),
                            "always_allow": bool(dec.get("always_allow", False)),
                            "reason": str(dec.get("reason", "")),
                        },
                    }
                )
                continue

            # Server -> Client callback: ask.request
            if msg.get("method") == "ask.request" and "id" in msg:
                params = msg.get("params") or {}
                _, on_ask = self._callbacks_for(str(params.get("session_id") or ""))
                result: dict[str, Any] = {"cancelled": True}
                if on_ask is not None:
                    try:
                        value = on_ask(params)
                    except Exception:
                        value = None
                    if isinstance(value, str):
                        result = {"answer": value}
                    elif isinstance(value, dict):
                        result = value
                self._send({"id": msg["id"], "result": result})
                continue

            # Response to client RPC call
            req_id = str(msg.get("id", ""))
            with self._lock:
                waiter = self._pending.pop(req_id, None)
            if waiter is not None:
                ev_obj, holder = waiter
                holder.update(msg)
                ev_obj.set()

    def call(self, method: str, params: dict[str, Any] | None = None, timeout: float = 600.0) -> Any:
        with self._lock:
            if self._stopped:
                raise MoteProcessError("mote rpc reader closed")
            self._next_id += 1
            req_id = f"py-{self._next_id}"
            ev = threading.Event()
            holder: dict[str, Any] = {}
            self._pending[req_id] = (ev, holder)
        try:
            self._send({"id": req_id, "method": method, "params": params or {}})
            if not ev.wait(timeout):
                raise MoteTimeoutError(f"mote rpc method {method} timed out")
        finally:
            with self._lock:
                self._pending.pop(req_id, None)
        if "error" in holder and holder["error"]:
            err = holder["error"]
            if isinstance(err, dict):
                message = str(err.get("message", "rpc error"))
                code = err.get("code")
                if isinstance(code, int):
                    raise MoteRPCError(message, rpc_code=code, data=err.get("data"))
                raise MoteProcessError(message)
            raise MoteProcessError(str(err))
        return holder.get("result")

    def initialize(self) -> dict[str, Any]:
        return self.call("initialize")

    def capabilities(self) -> dict[str, Any]:
        return self.call("capabilities")

    def models_list(self, session_id: str = "") -> dict[str, Any]:
        return self.call("models.list", {"session_id": session_id})

    def create_session(self, title: str = "", session_id: str = "") -> dict[str, Any]:
        return self.call("session.create", {"title": title, "session_id": session_id})

    def list_sessions(self, limit: int | None = None, include_subagents: bool = False) -> list[dict[str, Any]]:
        params: dict[str, Any] = {}
        if limit is not None:
            params["limit"] = limit
        if include_subagents:
            params["include_subagents"] = True
        res = self.call("session.list", params)
        return res.get("sessions") or []

    def rename_session(self, session_id: str, title: str) -> dict[str, Any]:
        res = self.call("session.rename", {"session_id": session_id, "title": title})
        return res.get("session") or res

    def delete_session(self, session_id: str) -> bool:
        return bool(self.call("session.delete", {"session_id": session_id}).get("ok"))

    def set_mode(self, session_id: str, mode: str) -> str:
        return str(self.call("session.mode", {"session_id": session_id, "mode": mode}).get("mode", ""))

    def set_effort(self, session_id: str, level: str) -> str:
        return str(self.call("session.effort", {"session_id": session_id, "level": level}).get("level", ""))

    def session_usage(self, session_id: str) -> dict[str, Any]:
        return self.call("session.usage", {"session_id": session_id})

    def search_sessions(self, query: str, limit: int = 0) -> list[dict[str, Any]]:
        return self.call("session.search", {"query": query, "limit": limit}).get("hits") or []

    def changes(self, session_id: str, message_id: str = "") -> list[dict[str, Any]]:
        res = self.call("session.changes", {"session_id": session_id, "message_id": message_id})
        return res.get("changes") or []

    def diff(self, session_id: str, message_id: str = "", max_preview_bytes: int = 0) -> dict[str, Any]:
        return self.call(
            "session.diff",
            {
                "session_id": session_id,
                "message_id": message_id,
                "max_preview_bytes": max_preview_bytes,
            },
        )

    def preview_rewind(self, session_id: str, message_id: str) -> dict[str, Any]:
        return self.call("session.rewind_preview", {"session_id": session_id, "message_id": message_id})

    def export_session(self, session_id: str, format: str = "markdown") -> dict[str, Any]:
        return self.call("session.export", {"session_id": session_id, "format": format})

    def history(self, session_id: str) -> dict[str, Any]:
        return self.call("session.history", {"session_id": session_id})

    def state(self, session_id: str) -> dict[str, Any]:
        return self.call("session.state", {"session_id": session_id})

    def session_events(self, session_id: str, from_seq: int = 0) -> dict[str, Any]:
        return self.call("session.events", {"session_id": session_id, "from_seq": from_seq})

    def run_goal(
        self,
        session_id: str,
        goal: str,
        verify: str = "",
        max_cycles: int = 8,
        *,
        on_event: Callable[[dict[str, Any]], None] | None = None,
        on_approval: Callable[[dict[str, Any]], Any] | None = None,
        on_ask: Callable[[dict[str, Any]], Any] | None = None,
        timeout: float = 3600.0,
    ) -> dict[str, Any]:
        def forward(event: dict[str, Any]) -> None:
            if on_event is not None and event.get("session_id") == session_id:
                on_event(event)

        with self._callback_lock:
            previous = self._session_callbacks.get(session_id)
            if on_approval is not None or on_ask is not None:
                self._session_callbacks[session_id] = (
                    on_approval if on_approval is not None else self._on_approval,
                    on_ask if on_ask is not None else self._on_ask,
                )
            if on_event is not None:
                self._event_callbacks.append(forward)
        try:
            return self.call(
                "goal.run",
                {"session_id": session_id, "goal": goal, "verify": verify, "max_cycles": max_cycles},
                timeout=timeout,
            )
        finally:
            with self._callback_lock:
                if on_event is not None and forward in self._event_callbacks:
                    self._event_callbacks.remove(forward)
                if on_approval is not None or on_ask is not None:
                    if previous is None:
                        self._session_callbacks.pop(session_id, None)
                    else:
                        self._session_callbacks[session_id] = previous

    def goal_status(self, session_id: str) -> dict[str, Any]:
        return self.call("goal.status", {"session_id": session_id})

    def stop_goal(self, session_id: str) -> dict[str, Any]:
        return self.call("goal.stop", {"session_id": session_id})

    def compact(self, session_id: str) -> dict[str, Any]:
        return self.call("session.compact", {"session_id": session_id})

    def rewind(self, session_id: str, message_id: str) -> dict[str, Any]:
        return self.call("session.rewind", {"session_id": session_id, "message_id": message_id})

    def fork(self, session_id: str, message_id: str = "", title: str = "") -> dict[str, Any]:
        return self.call(
            "session.fork",
            {"session_id": session_id, "message_id": message_id, "title": title},
        )

    def switch_model(self, session_id: str, provider: str, model: str) -> bool:
        return bool(
            self.call("model.switch", {"session_id": session_id, "provider": provider, "model": model}).get("ok")
        )

    def run_turn(
        self,
        session_id: str,
        prompt: str,
        on_event: Callable[[dict[str, Any]], None] | None = None,
        output_schema: dict[str, Any] | None = None,
        *,
        images: list[dict[str, Any]] | None = None,
        on_approval: Callable[[dict[str, Any]], Any] | None = None,
        on_ask: Callable[[dict[str, Any]], Any] | None = None,
        timeout: float = 600.0,
    ) -> dict[str, Any]:
        def forward(event: dict[str, Any]) -> None:
            if on_event is not None and event.get("session_id") == session_id:
                on_event(event)

        with self._callback_lock:
            previous = self._session_callbacks.get(session_id)
            if on_approval is not None or on_ask is not None:
                self._session_callbacks[session_id] = (
                    on_approval if on_approval is not None else self._on_approval,
                    on_ask if on_ask is not None else self._on_ask,
                )
            if on_event is not None:
                self._event_callbacks.append(forward)
        try:
            params: dict[str, Any] = {
                "session_id": session_id,
                "prompt": prompt,
                "output_schema": output_schema,
            }
            if images:
                params["images"] = images
            return self.call("turn.run", params, timeout=timeout)
        finally:
            with self._callback_lock:
                if on_event is not None and forward in self._event_callbacks:
                    self._event_callbacks.remove(forward)
                if on_approval is not None or on_ask is not None:
                    if previous is None:
                        self._session_callbacks.pop(session_id, None)
                    else:
                        self._session_callbacks[session_id] = previous

    def steer(self, session_id: str, instruction: str) -> dict[str, Any]:
        return self.call("turn.steer", {"session_id": session_id, "instruction": instruction})

    def followup(self, session_id: str, prompt: str, images: list[dict[str, Any]] | None = None) -> dict[str, Any]:
        """Deprecated. Use HTTP run_turn with queue_mode="enqueue" to continue after cancellation."""
        params: dict[str, Any] = {"session_id": session_id, "prompt": prompt}
        if images:
            params["images"] = images
        return self.call("turn.followup", params)

    def queue_list(self, session_id: str) -> dict[str, Any]:
        res = self.call("queue.list", {"session_id": session_id})
        return {
            "revision": res["revision"],
            "steering": res.get("steering") or [],
            "followup": res.get("followup") or [],
        }

    def queue_update(
        self,
        session_id: str,
        item_id: str,
        *,
        text: str | None = None,
        images: list[dict[str, Any]] | None = None,
        expected_revision: int | None = None,
    ) -> dict[str, Any]:
        params: dict[str, Any] = {"session_id": session_id, "id": item_id}
        if text is not None:
            params["text"] = text
        if images is not None:
            params["images"] = images
        if expected_revision is not None:
            params["expected_revision"] = expected_revision
        return self.call("queue.update", params)

    def queue_remove(self, session_id: str, item_id: str) -> bool:
        return bool(self.call("queue.remove", {"session_id": session_id, "id": item_id}).get("removed"))

    def queue_clear(self, session_id: str) -> bool:
        return bool(self.call("queue.clear", {"session_id": session_id}).get("ok"))

    def cancel(self, session_id: str) -> dict[str, Any]:
        return self.call("turn.cancel", {"session_id": session_id})

    def skills_list(self) -> list[dict[str, Any]]:
        return self.call("skills.list").get("skills") or []

    def mcp_status(self) -> list[dict[str, Any]]:
        return self.call("mcp.status").get("servers") or []

    def mcp_reload(self) -> list[dict[str, Any]]:
        return self.call("mcp.reload").get("servers") or []

    def plugins_list(self) -> list[dict[str, Any]]:
        return self.call("plugins.list").get("plugins") or []

    def agents_list(self, session_id: str) -> list[dict[str, Any]]:
        return self.call("agents.list", {"session_id": session_id}).get("agents") or []

    def agents_report(self, session_id: str, agent_id: str) -> dict[str, Any]:
        return self.call("agents.report", {"session_id": session_id, "agent_id": agent_id})

    def agents_steer(self, session_id: str, agent_id: str, instruction: str) -> bool:
        return bool(
            self.call(
                "agents.steer",
                {"session_id": session_id, "agent_id": agent_id, "instruction": instruction},
            ).get("ok")
        )

    def agents_stop(self, session_id: str, agent_id: str) -> bool:
        return bool(self.call("agents.stop", {"session_id": session_id, "agent_id": agent_id}).get("stopped"))

    def doctor(self) -> dict[str, Any]:
        return self.call("doctor")

    def audit_list(self, session_id: str = "", limit: int = 100) -> list[dict[str, Any]]:
        res = self.call("audit.list", {"session_id": session_id, "limit": limit})
        return res.get("audit_events") or []

    def close(self) -> None:
        if self._proc.stdin:
            try:
                self._proc.stdin.close()
            except Exception:
                pass
        if self._proc.poll() is None:
            self._proc.terminate()
        try:
            self._proc.wait(timeout=3)
        except subprocess.TimeoutExpired:
            self._proc.kill()
            self._proc.wait()
        if self._reader is not threading.current_thread():
            self._reader.join(timeout=3)
        if self._proc.stdout:
            self._proc.stdout.close()
        if self._proc.stderr:
            self._proc.stderr.close()

    def __enter__(self) -> "MoteSubprocessClient":
        return self

    def __exit__(self, *_: Any) -> None:
        self.close()
