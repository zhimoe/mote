"""Optional async HTTP transport for Python web servers."""

from __future__ import annotations

import asyncio
import inspect
import json
from typing import Any, AsyncGenerator, AsyncIterator, Callable
from urllib.parse import quote, urlencode

from ._sse import aiter_sse
from ._stream import (
    TurnResult,
    _approval_request,
    _ask_request,
    _upsert_call,
    normalize_approval,
)
from .errors import (
    MoteHTTPError,
    MoteStreamError,
    MoteTimeoutError,
    http_error,
)


def _session(sid: str, action: str) -> str:
    return f"/api/v1/sessions/{quote(sid, safe='')}/{action}"


def _session_base(sid: str) -> str:
    return f"/api/v1/sessions/{quote(sid, safe='')}"


async def _maybe_await(value: Any) -> Any:
    if inspect.isawaitable(value):
        return await value
    return value


class AsyncMoteHTTPClient:
    """Reuse one client per worker, closing it with async with or aclose()."""

    def __init__(self, base_url: str = "http://127.0.0.1:4096", bearer_token: str = "") -> None:
        try:
            import httpx
        except ImportError as exc:
            raise ImportError("Install mote-sdk[async] to use AsyncMoteHTTPClient") from exc
        self.base_url = base_url.rstrip("/")
        self.bearer_token = bearer_token
        headers = {"Authorization": f"Bearer {bearer_token}"} if bearer_token else {}
        self._client = httpx.AsyncClient(
            base_url=self.base_url,
            headers=headers,
            timeout=httpx.Timeout(600, connect=10),
            trust_env=False,
        )

    async def __aenter__(self) -> "AsyncMoteHTTPClient":
        return self

    async def __aexit__(self, *_: Any) -> None:
        await self.aclose()

    async def aclose(self) -> None:
        await self._client.aclose()

    async def _request(
        self,
        method: str,
        path: str,
        *,
        json_body: Any = None,
        params: dict[str, Any] | None = None,
        content: Any = None,
        raw: bool = False,
        headers: dict[str, str] | None = None,
        idempotency_key: str = "",
        request_id: str = "",
        timeout: Any = None,
    ) -> Any:
        request_headers: dict[str, str] = dict(headers or {})
        if idempotency_key:
            request_headers["Idempotency-Key"] = idempotency_key
        if request_id:
            request_headers["X-Request-ID"] = request_id
        if params:
            params = {k: v for k, v in params.items() if v is not None}
        kwargs: dict[str, Any] = {}
        if json_body is not None:
            kwargs["json"] = json_body
        if params:
            kwargs["params"] = params
        if content is not None:
            kwargs["content"] = content
        if timeout is not None:
            kwargs["timeout"] = timeout
        response = await self._client.request(method, path, headers=request_headers or None, **kwargs)
        if response.status_code >= 400:
            raise http_error(
                str(response.request.url),
                response.status_code,
                response.headers,
                response.content,
            )
        if raw:
            return response.content
        if response.status_code == 204 or not response.content:
            return None
        return response.json()

    # ------------------------------------------------------------------
    # Host, models, diagnostics
    # ------------------------------------------------------------------

    async def health(self) -> dict:
        return await self._request("GET", "/health")

    async def readyz(self) -> bool:
        try:
            return 200 <= (await self._client.get("/readyz")).status_code < 300
        except Exception:
            return False

    async def doctor(self) -> dict:
        return await self._request("GET", "/api/v1/doctor")

    async def capabilities(self) -> dict:
        return await self._request("GET", "/api/v1/capabilities")

    async def models(self, session_id: str = "") -> dict:
        return await self._request("GET", "/api/v1/models", params={"session_id": session_id or None})

    async def skills(self) -> list[dict]:
        return (await self._request("GET", "/api/v1/skills")).get("skills") or []

    async def mcp_status(self) -> list[dict]:
        return (await self._request("GET", "/api/v1/mcp")).get("servers") or []

    async def plugins(self) -> list[dict]:
        return (await self._request("GET", "/api/v1/plugins")).get("plugins") or []

    async def audit(self, session_id: str = "", limit: int = 50) -> list[dict]:
        params: dict[str, Any] = {"limit": limit}
        if session_id:
            params["session_id"] = session_id
        return (await self._request("GET", "/api/v1/audit", params=params)).get("audit_events") or []

    async def reload(self) -> dict:
        return await self._request("POST", "/api/v1/reload", json_body={})

    async def switch_model(self, session_id: str, provider: str, model: str) -> dict:
        return await self._request(
            "POST",
            "/api/v1/model",
            json_body={"session_id": session_id, "provider": provider, "model": model},
        )

    async def set_mode(self, session_id: str, mode: str) -> str:
        res = await self._request("POST", "/api/v1/mode", json_body={"session_id": session_id, "mode": mode})
        return str(res.get("mode", ""))

    async def set_effort(self, session_id: str, level: str) -> str:
        res = await self._request("POST", _session(session_id, "effort"), json_body={"level": level})
        return str(res.get("level", ""))

    # ------------------------------------------------------------------
    # Sessions
    # ------------------------------------------------------------------

    async def create_session(self, title: str = "", *, id: str = "") -> dict:
        body: dict[str, Any] = {"title": title}
        if id:
            body["id"] = id
        return await self._request("POST", "/api/v1/sessions", json_body=body)

    async def list_sessions(self) -> list[dict]:
        return (await self._request("GET", "/api/v1/sessions")).get("sessions") or []

    async def delete_session(self, session_id: str, *, purge_files: bool = False) -> None:
        params = {"purge_files": "true"} if purge_files else None
        await self._request("DELETE", _session_base(session_id), params=params)

    async def rename_session(self, session_id: str, title: str) -> dict:
        res = await self._request("POST", _session(session_id, "rename"), json_body={"title": title})
        return res.get("session") or res

    async def state(self, session_id: str) -> dict:
        return await self._request("GET", _session(session_id, "state"))

    async def messages(self, session_id: str) -> dict:
        return await self._request("GET", _session(session_id, "messages"))

    async def traces(self, session_id: str) -> list[dict]:
        return (await self._request("GET", _session(session_id, "traces"))).get("traces") or []

    async def usage(self, session_id: str) -> dict:
        return await self._request("GET", _session(session_id, "usage"))

    async def search_sessions(self, query: str, limit: int = 0) -> list[dict]:
        params: dict[str, Any] = {"q": query}
        if limit > 0:
            params["limit"] = limit
        return (await self._request("GET", "/api/v1/sessions/search", params=params)).get("hits") or []

    async def changes(self, session_id: str, message_id: str = "") -> list[dict]:
        params = {"message_id": message_id} if message_id else None
        return (await self._request("GET", _session(session_id, "changes"), params=params)).get("changes") or []

    async def diff(self, session_id: str, message_id: str = "", max_preview_bytes: int = 0) -> dict:
        params: dict[str, Any] = {}
        if message_id:
            params["message_id"] = message_id
        if max_preview_bytes > 0:
            params["max_preview_bytes"] = max_preview_bytes
        return await self._request("GET", _session(session_id, "diff"), params=params or None)

    async def preview_rewind(self, session_id: str, message_id: str) -> dict:
        return await self._request("POST", _session(session_id, "rewind/preview"), json_body={"message_id": message_id})

    async def export_session(self, session_id: str, format: str = "markdown") -> dict:
        return await self._request("GET", _session(session_id, "export"), params={"format": format})

    async def fork(self, session_id: str, message_id: str = "", title: str = "") -> dict:
        return await self._request(
            "POST",
            _session(session_id, "fork"),
            json_body={"message_id": message_id, "title": title},
        )

    async def rewind(self, session_id: str, message_id: str) -> dict:
        return await self._request("POST", _session(session_id, "rewind"), json_body={"message_id": message_id})

    async def start_goal(
        self,
        session_id: str,
        goal: str,
        verify: str = "",
        max_cycles: int = 8,
        *,
        max_cost_usd: float = 0.0,
    ) -> dict:
        payload: dict[str, Any] = {"goal": goal, "verify": verify, "max_cycles": max_cycles}
        if max_cost_usd > 0:
            payload["max_cost_usd"] = max_cost_usd
        return await self._request("POST", _session(session_id, "goal"), json_body=payload)

    async def goal_status(self, session_id: str) -> dict:
        return await self._request("GET", _session(session_id, "goal"))

    async def stop_goal(self, session_id: str) -> dict:
        return await self._request("POST", _session(session_id, "goal/stop"), json_body={})

    async def compact(self, session_id: str) -> dict:
        return await self._request("POST", _session(session_id, "compact"), json_body={})

    # ------------------------------------------------------------------
    # Turns, queues, interactions
    # ------------------------------------------------------------------

    async def run_turn(
        self,
        session_id: str,
        prompt: str,
        wait: bool = False,
        output_schema: dict | None = None,
        *,
        idempotency_key: str = "",
        images: list[dict] | None = None,
        queue_mode: str = "reject",
        request_id: str = "",
    ) -> dict:
        body = dict(
            prompt=prompt,
            wait=wait,
            output_schema=output_schema,
            images=images or [],
            queue_mode=queue_mode,
        )
        return await self._request(
            "POST",
            _session(session_id, "prompt"),
            json_body=body,
            idempotency_key=idempotency_key,
            request_id=request_id,
        )

    async def run(
        self,
        session_id: str,
        prompt: str,
        *,
        on_event: Callable[[dict[str, Any]], Any] | None = None,
        on_approval: Callable[[dict[str, Any]], Any] | None = None,
        on_ask: Callable[[dict[str, Any]], Any] | None = None,
        output_schema: Any = None,
        images: list[dict] | None = None,
        idempotency_key: str = "",
        request_id: str = "",
        queue_mode: str = "reject",
        timeout: float | None = 600.0,
        reconnect: bool = True,
    ) -> TurnResult:
        """Async streaming turn with approval/question callbacks (sync or async)."""
        state = await self.state(session_id)
        cursor = int(state.get("last_seq") or 0)
        started = await self.run_turn(
            session_id,
            prompt,
            wait=False,
            output_schema=output_schema,
            idempotency_key=idempotency_key,
            images=images,
            queue_mode=queue_mode,
            request_id=request_id,
        )
        trace_started = started.get("trace") or {}
        turn_id = str(trace_started.get("turn_id") or "")
        if not turn_id:
            raise MoteStreamError("prompt response did not include a turn id")

        terminal_run: dict[str, Any] | None = None
        try:
            run_rec = await self.run_status(session_id, turn_id)
            if run_rec.get("status") in ("finished", "interrupted"):
                terminal_run = run_rec
        except Exception:
            terminal_run = None

        events: list[dict[str, Any]] = []
        tool_calls: list[dict[str, Any]] = []
        text = ""
        thinking = ""
        stop_reason = ""
        steps = 0
        duration_ms = 0
        usage: dict[str, Any] = {}
        error_message = ""
        done_seen = False

        async def handle(event: dict[str, Any]) -> bool:
            nonlocal text, thinking, stop_reason, steps, duration_ms, usage, error_message, done_seen
            events.append(event)
            if on_event is not None:
                await _maybe_await(on_event(event))
            event_type = event.get("type", "")
            payload = event.get("payload") or {}
            relevant = not event.get("turn_id") or event.get("turn_id") == turn_id
            if event_type == "text_delta":
                if relevant and isinstance(payload.get("text"), str):
                    text += payload["text"]
            elif event_type == "thinking_delta":
                if relevant and isinstance(payload.get("text"), str):
                    thinking += payload["text"]
            elif event_type == "tool_call_start":
                if relevant and isinstance(payload.get("call_id"), str):
                    record = _upsert_call(tool_calls, payload["call_id"], str(payload.get("tool_name", "")))
                    if isinstance(payload.get("risk_level"), str):
                        record["risk_level"] = payload["risk_level"]
                    if isinstance(payload.get("args"), dict):
                        record["args"] = payload["args"]
            elif event_type == "tool_call_result":
                if relevant and isinstance(payload.get("call_id"), str):
                    record = _upsert_call(tool_calls, payload["call_id"], str(payload.get("tool_name", "")))
                    if isinstance(payload.get("tool_name"), str) and payload["tool_name"]:
                        record["tool_name"] = payload["tool_name"]
                    for key in ("status", "is_error", "content", "duration_ms", "exit_code", "timed_out", "spill_path"):
                        if key in payload and (payload[key] is not None or key == "exit_code"):
                            record[key] = payload[key]
            elif event_type == "approval_required":
                if relevant:
                    request = _approval_request(event)
                    if on_approval is None:
                        decision = normalize_approval(None)
                    else:
                        try:
                            decision = normalize_approval(await _maybe_await(on_approval(request)))
                        except Exception as exc:
                            decision = {
                                "approved": False,
                                "always_allow": False,
                                "reason": f"approval handler failed: {exc}",
                            }
                    try:
                        await self.approve(request["approval_id"], decision)
                    except MoteHTTPError as exc:
                        if exc.code != 409:
                            raise
            elif event_type == "ask_required":
                if relevant:
                    request = _ask_request(event)
                    response: dict[str, Any] = {"cancelled": True}
                    if on_ask is not None:
                        try:
                            value = await _maybe_await(on_ask(request))
                        except Exception:
                            value = None
                        if isinstance(value, str):
                            response = {"answer": value}
                        elif isinstance(value, dict):
                            response = value
                    try:
                        await self.answer(request["ask_id"], response)
                    except MoteHTTPError as exc:
                        if exc.code != 409:
                            raise
            elif event_type == "error":
                if relevant and isinstance(payload.get("error"), str):
                    error_message = payload["error"]
            elif event_type == "done":
                if relevant:
                    done_seen = True
                    if isinstance(payload.get("stop_reason"), str):
                        stop_reason = payload["stop_reason"]
                    if isinstance(payload.get("steps"), int):
                        steps = payload["steps"]
                    if isinstance(payload.get("duration_ms"), int):
                        duration_ms = payload["duration_ms"]
                    if isinstance(payload.get("usage"), dict):
                        usage = payload["usage"]
            return done_seen

        gen = self.stream_events(
            session_id,
            str(cursor),
            reconnect=reconnect and terminal_run is None,
        )

        async def _consume_stream() -> bool:
            nonlocal done_seen
            if terminal_run is not None:
                try:
                    first = await asyncio.wait_for(anext(gen), 0.5)
                except (asyncio.TimeoutError, TimeoutError, StopAsyncIteration):
                    return False
                done_seen = await handle(first)
            if not done_seen:
                async for event in gen:
                    if await handle(event):
                        done_seen = True
                        break
            return True

        try:
            if timeout is not None and terminal_run is None:
                consumed = await asyncio.wait_for(_consume_stream(), timeout)
            else:
                consumed = await _consume_stream()
            if not consumed and terminal_run is not None:
                await gen.aclose()
                return await self._collect_terminal(session_id, turn_id, terminal_run)
        except asyncio.CancelledError:
            try:
                await asyncio.shield(self.cancel(session_id))
            except Exception:
                pass
            raise
        except (MoteTimeoutError, asyncio.TimeoutError, TimeoutError, OSError) as exc:
            if terminal_run is not None:
                return await self._collect_terminal(session_id, turn_id, terminal_run)
            if isinstance(exc, MoteTimeoutError):
                raise
            raise MoteTimeoutError(f"event stream timed out while waiting for {turn_id}") from exc
        finally:
            await gen.aclose()

        if not done_seen:
            if terminal_run is not None:
                return await self._collect_terminal(session_id, turn_id, terminal_run)
            raise MoteStreamError(f"event stream ended before turn {turn_id} completed")

        trace_obj: dict[str, Any] | None = None
        try:
            for item in await self.traces(session_id):
                if item.get("turn_id") == turn_id:
                    trace_obj = item
                    break
        except Exception:
            trace_obj = None
        run_obj: dict[str, Any] | None = None
        try:
            run_obj = await self.run_status(session_id, turn_id)
        except Exception:
            run_obj = None
        return TurnResult(
            session_id=session_id,
            turn_id=turn_id,
            events=events,
            text=text,
            thinking=thinking,
            tool_calls=tool_calls,
            stop_reason=stop_reason
            or str((trace_obj or {}).get("stop_reason") or (run_obj or {}).get("stop_reason") or ""),
            steps=steps or int((trace_obj or {}).get("steps") or 0),
            duration_ms=duration_ms or int((trace_obj or {}).get("duration_ms") or 0),
            usage=usage or dict((trace_obj or {}).get("usage") or {}),
            error=error_message or str((trace_obj or {}).get("error") or ""),
            trace=trace_obj,
            run=run_obj,
        )

    async def _collect_terminal(self, session_id: str, turn_id: str, run: dict[str, Any]) -> TurnResult:
        trace_obj: dict[str, Any] | None = None
        try:
            for item in await self.traces(session_id):
                if item.get("turn_id") == turn_id:
                    trace_obj = item
                    break
        except Exception:
            trace_obj = None
        text = ""
        thinking = ""
        try:
            history = await self.messages(session_id)
        except Exception:
            history = None
        if isinstance(history, dict):
            for message in reversed(history.get("messages") or []):
                role = message.get("role")
                if role == "user" and message.get("kind", "") != "steer":
                    break
                if role == "assistant" and message.get("content"):
                    text = str(message.get("content", ""))
                    thinking = str(message.get("thinking", "") or "")
                    break
        return TurnResult(
            session_id=session_id,
            turn_id=turn_id,
            text=text,
            thinking=thinking,
            stop_reason=str(run.get("stop_reason") or (trace_obj or {}).get("stop_reason") or ""),
            steps=int((trace_obj or {}).get("steps") or 0),
            duration_ms=int((trace_obj or {}).get("duration_ms") or 0),
            usage=dict((trace_obj or {}).get("usage") or {}),
            error=str((trace_obj or {}).get("error") or ""),
            trace=trace_obj,
            run=run,
        )

    async def steer(self, session_id: str, instruction: str) -> dict:
        return await self._request("POST", _session(session_id, "steer"), json_body={"instruction": instruction})

    async def cancel(self, session_id: str) -> dict:
        return await self._request("POST", _session(session_id, "cancel"), json_body={})

    async def run_status(self, session_id: str, turn_id: str) -> dict:
        return await self._request("GET", _session(session_id, "runs/" + quote(turn_id, safe="")))

    async def wait_for_turn(
        self, session_id: str, turn_id: str, timeout: float = 600.0, poll_interval: float = 0.2
    ) -> dict:
        deadline = asyncio.get_running_loop().time() + timeout
        while True:
            run = await self.run_status(session_id, turn_id)
            if run.get("status") in ("finished", "interrupted"):
                return run
            if asyncio.get_running_loop().time() >= deadline:
                raise MoteTimeoutError(f"turn {turn_id} did not finish within {timeout}s (status: {run.get('status')})")
            await asyncio.sleep(poll_interval)

    async def retry(self, session_id: str, turn_id: str, *, idempotency_key: str) -> dict:
        path = _session(session_id, "runs/" + quote(turn_id, safe="") + "/retry")
        return await self._request("POST", path, json_body={}, idempotency_key=idempotency_key)

    async def queue(self, session_id: str) -> dict:
        data = await self._request("GET", _session(session_id, "queue"))
        return {
            "revision": data["revision"],
            "steering": data.get("steering") or [],
            "followup": data.get("followup") or [],
        }

    async def update_queue_item(
        self,
        session_id: str,
        item_id: str,
        *,
        text: str | None = None,
        images: list[dict] | None = None,
        expected_revision: int | None = None,
    ) -> dict:
        body: dict[str, Any] = {}
        if text is not None:
            body["text"] = text
        if images is not None:
            body["images"] = images
        if expected_revision is not None:
            body["expected_revision"] = expected_revision
        return await self._request(
            "PATCH",
            _session(session_id, "queue/" + quote(item_id, safe="")),
            json_body=body,
        )

    async def withdraw(self, session_id: str, item_id: str) -> bool:
        path = _session(session_id, "queue/" + quote(item_id, safe=""))
        return bool((await self._request("DELETE", path))["removed"])

    async def clear_queue(self, session_id: str) -> dict:
        return await self._request("POST", _session(session_id, "queue/clear"), json_body={})

    async def followup(self, session_id: str, prompt: str, images: list[dict] | None = None) -> dict:
        """Deprecated. Use HTTP run_turn with queue_mode="enqueue" to continue after cancellation."""
        body: dict[str, Any] = {"prompt": prompt}
        if images:
            body["images"] = images
        return await self._request("POST", _session(session_id, "followup"), json_body=body)

    async def approve(
        self,
        approval_id: str,
        approved: bool | dict,
        always_allow: bool = False,
        reason: str = "",
    ) -> dict:
        if isinstance(approved, dict):
            body = {
                "approved": bool(approved.get("approved", False)),
                "always_allow": bool(approved.get("always_allow", False)),
                "reason": str(approved.get("reason", "")),
            }
        else:
            body = {
                "approved": bool(approved),
                "always_allow": bool(always_allow),
                "reason": reason,
            }
        return await self._request("POST", "/api/v1/approvals/" + quote(approval_id, safe=""), json_body=body)

    async def answer(self, ask_id: str, answer: str | dict) -> dict:
        body = {"answer": answer} if isinstance(answer, str) else dict(answer)
        return await self._request("POST", "/api/v1/asks/" + quote(ask_id, safe=""), json_body=body)

    # ------------------------------------------------------------------
    # Files and artifacts
    # ------------------------------------------------------------------

    async def upload(self, session_id: str, name: str, content: bytes | AsyncIterator[bytes]) -> dict:
        path = _session(session_id, "uploads") + "?" + urlencode({"name": name})
        return await self._request("POST", path, content=content, headers={"Content-Type": "application/octet-stream"})

    async def register_input(self, session_id: str, path: str, sha256: str) -> dict:
        return await self._request(
            "POST",
            _session(session_id, "uploads/register"),
            json_body={"path": path, "sha256": sha256},
        )

    async def artifacts(self, session_id: str) -> list[dict]:
        return (await self._request("GET", _session(session_id, "artifacts")))["artifacts"]

    async def download(self, session_id: str, artifact_id: str) -> bytes:
        path = _session(session_id, "artifacts/" + quote(artifact_id, safe=""))
        return await self._request("GET", path, raw=True)

    # ------------------------------------------------------------------
    # Agents and extensions
    # ------------------------------------------------------------------

    async def list_agents(self, session_id: str) -> list[dict]:
        return (await self._request("GET", _session(session_id, "agents"))).get("agents") or []

    async def agent_report(self, session_id: str, agent_id: str) -> dict:
        return await self._request("GET", _session(session_id, "agents/" + quote(agent_id, safe="")))

    async def steer_agent(self, session_id: str, agent_id: str, instruction: str) -> dict:
        return await self._request(
            "POST",
            _session(session_id, "agents/" + quote(agent_id, safe="") + "/steer"),
            json_body={"instruction": instruction},
        )

    async def stop_agent(self, session_id: str, agent_id: str) -> bool:
        res = await self._request(
            "POST",
            _session(session_id, "agents/" + quote(agent_id, safe="") + "/stop"),
            json_body={},
        )
        return bool(res.get("stopped"))

    # ------------------------------------------------------------------
    # Event streaming
    # ------------------------------------------------------------------

    async def stream_events(
        self,
        session_id: str,
        last_event_id: str = "",
        *,
        reconnect: bool = False,
        max_attempts: int = 5,
        base_delay: float = 0.25,
        max_delay: float = 5.0,
        on_reconnect: Callable[[dict[str, Any]], None] | None = None,
    ) -> AsyncGenerator[dict, None]:
        """Resume via Last-Event-ID. Use contextlib.aclosing when breaking early."""
        cursor = str(last_event_id) if last_event_id not in ("", None) else ""
        attempts = 0
        while True:
            error: Exception | None = None
            retry_after_stream = False
            try:
                headers = {"Accept": "text/event-stream"}
                if cursor:
                    headers["Last-Event-ID"] = cursor
                async with self._client.stream("GET", _session(session_id, "events"), headers=headers) as response:
                    if response.status_code >= 400:
                        raw = await response.aread()
                        converted = http_error(
                            str(response.request.url),
                            response.status_code,
                            response.headers,
                            raw,
                        )
                        if response.status_code >= 500 and reconnect:
                            error = converted
                        else:
                            raise converted
                    else:
                        async for message in aiter_sse(response.aiter_lines()):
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
                        if reconnect:
                            retry_after_stream = True
                            error = MoteStreamError("event stream ended; reconnecting")
            except MoteStreamError:
                raise
            except MoteHTTPError as exc:
                if exc.code < 500 or not reconnect:
                    raise
                error = exc
            except Exception as exc:
                # httpx transport errors (ReadError, ConnectError, ...) are
                # retried only when reconnect is enabled.
                module = type(exc).__module__.split(".")[0]
                if not reconnect or module not in ("httpx", "httpcore"):
                    raise
                error = exc
            if not reconnect and not retry_after_stream:
                return
            if not reconnect:
                return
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
            await asyncio.sleep(delay)
