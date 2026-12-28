"""Shared streaming turn runner and result models for Python clients."""

from __future__ import annotations

from dataclasses import dataclass, field
import time
from typing import Any, Callable, Iterator, Protocol

from .errors import MoteHTTPError, MoteStreamError, MoteTimeoutError


@dataclass
class ApprovalDecision:
    approved: bool
    always_allow: bool = False
    reason: str = ""


@dataclass
class TurnResult:
    """Assembled result of a streamed turn.

    ``events`` contains every SSE event seen during the turn, ``tool_calls``
    lists calls merged from ``tool_call_start``/``tool_call_result`` events, and
    ``trace``/``run`` carry the persisted trace and run record when available.
    """

    session_id: str
    turn_id: str
    events: list[dict[str, Any]] = field(default_factory=list)
    text: str = ""
    thinking: str = ""
    tool_calls: list[dict[str, Any]] = field(default_factory=list)
    stop_reason: str = ""
    steps: int = 0
    duration_ms: int = 0
    usage: dict[str, Any] = field(default_factory=dict)
    error: str = ""
    trace: dict[str, Any] | None = None
    run: dict[str, Any] | None = None

    @property
    def ok(self) -> bool:
        """True when the turn stopped normally without an error event."""
        return not self.error and self.stop_reason not in {
            "error",
            "cancelled",
            "cost_limit",
            "loop_detected",
            "max_turns",
            "lease_expired",
        }


class StreamAdapter(Protocol):
    def get_state(self, session_id: str) -> dict[str, Any]: ...
    def start_prompt(self, session_id: str, prompt: str, options: dict[str, Any]) -> dict[str, Any]: ...
    def stream_events(
        self,
        session_id: str,
        last_event_id: str = "",
        *,
        reconnect: bool = False,
        timeout: float | None = None,
    ) -> Iterator[dict[str, Any]]: ...
    def approve(self, approval_id: str, decision: dict[str, Any]) -> Any: ...
    def answer(self, ask_id: str, response: dict[str, Any]) -> Any: ...
    def get_run(self, session_id: str, turn_id: str) -> dict[str, Any]: ...
    def get_traces(self, session_id: str) -> list[dict[str, Any]]: ...
    def get_messages(self, session_id: str) -> dict[str, Any] | None: ...
    def cancel(self, session_id: str) -> Any: ...


def normalize_approval(value: Any) -> dict[str, Any]:
    if isinstance(value, bool):
        return {"approved": value, "always_allow": False, "reason": ""}
    if isinstance(value, ApprovalDecision):
        return {"approved": value.approved, "always_allow": value.always_allow, "reason": value.reason}
    if isinstance(value, dict):
        return {
            "approved": bool(value.get("approved", False)),
            "always_allow": bool(value.get("always_allow", False)),
            "reason": str(value.get("reason", "")),
        }
    if hasattr(value, "approved"):
        return {
            "approved": bool(getattr(value, "approved")),
            "always_allow": bool(getattr(value, "always_allow", False)),
            "reason": str(getattr(value, "reason", "")),
        }
    return {"approved": False, "always_allow": False, "reason": "no approval handler registered"}


def resolve_approval(handler: Callable[[dict[str, Any]], Any] | None, request: dict[str, Any]) -> dict[str, Any]:
    if handler is None:
        return normalize_approval(None)
    try:
        return normalize_approval(handler(request))
    except Exception as exc:  # keep the turn consistent; deny with the reason
        return {"approved": False, "always_allow": False, "reason": f"approval handler failed: {exc}"}


def resolve_ask(handler: Callable[[dict[str, Any]], Any] | None, request: dict[str, Any]) -> dict[str, Any]:
    if handler is None:
        return {"cancelled": True}
    try:
        value = handler(request)
    except Exception:
        return {"cancelled": True}
    if isinstance(value, str):
        return {"answer": value}
    if isinstance(value, dict):
        return value
    return {"cancelled": True}


def _approval_request(event: dict[str, Any]) -> dict[str, Any]:
    payload = event.get("payload") or {}
    return {
        "approval_id": str(payload.get("approval_id", "")),
        "session_id": payload.get("session_id") or event.get("session_id"),
        "turn_id": payload.get("turn_id") or event.get("turn_id"),
        "tool_name": str(payload.get("tool_name", "")),
        "risk_level": payload.get("risk_level", "exec"),
        "summary": str(payload.get("summary", "")),
        "diff": payload.get("diff"),
        "args": payload.get("args"),
    }


def _ask_request(event: dict[str, Any]) -> dict[str, Any]:
    payload = event.get("payload") or {}
    return {
        "ask_id": str(payload.get("ask_id", "")),
        "session_id": payload.get("session_id") or event.get("session_id"),
        "turn_id": payload.get("turn_id") or event.get("turn_id"),
        "question": payload.get("question"),
        "options": payload.get("options"),
        "multiple": bool(payload.get("multiple", False)),
        "allow_other": bool(payload.get("allow_other", False)),
        "questions": payload.get("questions"),
    }


def _upsert_call(calls: list[dict[str, Any]], call_id: str, tool_name: str) -> dict[str, Any]:
    for call in calls:
        if call.get("call_id") == call_id:
            if tool_name and not call.get("tool_name"):
                call["tool_name"] = tool_name
            return call
    record = {"call_id": call_id, "tool_name": tool_name}
    calls.append(record)
    return record


def collect_terminal_result(adapter: StreamAdapter, session_id: str, turn_id: str, run: dict[str, Any]) -> TurnResult:
    trace: dict[str, Any] | None = None
    try:
        for item in adapter.get_traces(session_id):
            if item.get("turn_id") == turn_id:
                trace = item
                break
    except Exception:
        trace = None
    text = ""
    thinking = ""
    try:
        history = adapter.get_messages(session_id)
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
    stop_reason = str(run.get("stop_reason") or (trace or {}).get("stop_reason") or "")
    return TurnResult(
        session_id=session_id,
        turn_id=turn_id,
        text=text,
        thinking=thinking,
        stop_reason=stop_reason,
        steps=int((trace or {}).get("steps") or 0),
        duration_ms=int((trace or {}).get("duration_ms") or 0),
        usage=dict((trace or {}).get("usage") or {}),
        error=str((trace or {}).get("error") or ""),
        trace=trace,
        run=run,
    )


def run_streamed_turn(
    adapter: StreamAdapter,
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
    cancel_on_abort: bool = True,
) -> TurnResult:
    state = adapter.get_state(session_id)
    cursor = int(state.get("last_seq") or 0)
    options: dict[str, Any] = {
        "wait": False,
        "output_schema": output_schema,
        "queue_mode": queue_mode,
        "idempotency_key": idempotency_key,
        "request_id": request_id,
    }
    if images:
        options["images"] = images
    started = adapter.start_prompt(session_id, prompt, options)
    trace = started.get("trace") or {}
    turn_id = str(trace.get("turn_id") or "")
    if not turn_id:
        raise MoteStreamError("prompt response did not include a turn id")

    terminal_run: dict[str, Any] | None = None
    try:
        run = adapter.get_run(session_id, turn_id)
        if run.get("status") in ("finished", "interrupted"):
            terminal_run = run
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

    stream_timeout = 0.5 if terminal_run is not None else timeout
    deadline = (time.monotonic() + stream_timeout) if stream_timeout is not None else None
    try:
        stream = adapter.stream_events(
            session_id,
            str(cursor),
            reconnect=reconnect and terminal_run is None,
            timeout=stream_timeout,
        )
        for event in stream:
            if deadline is not None and time.monotonic() >= deadline:
                raise MoteTimeoutError(f"event stream timed out while waiting for {turn_id}")
            events.append(event)
            if on_event is not None:
                on_event(event)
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
                    for key, dest in (
                        ("status", "status"),
                        ("is_error", "is_error"),
                        ("content", "content"),
                        ("duration_ms", "duration_ms"),
                        ("exit_code", "exit_code"),
                        ("timed_out", "timed_out"),
                        ("spill_path", "spill_path"),
                    ):
                        if key in payload and (payload[key] is not None or key == "exit_code"):
                            record[dest] = payload[key]
            elif event_type == "approval_required":
                if relevant:
                    request = _approval_request(event)
                    decision = resolve_approval(on_approval, request)
                    try:
                        adapter.approve(request["approval_id"], decision)
                    except MoteHTTPError as exc:
                        if exc.code != 409:
                            raise
            elif event_type == "ask_required":
                if relevant:
                    request = _ask_request(event)
                    response = resolve_ask(on_ask, request)
                    try:
                        adapter.answer(request["ask_id"], response)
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
            if done_seen:
                break
    except KeyboardInterrupt:
        if cancel_on_abort:
            try:
                adapter.cancel(session_id)
            except Exception:
                pass
        raise
    except (MoteTimeoutError, TimeoutError, OSError) as exc:
        if terminal_run is not None:
            return collect_terminal_result(adapter, session_id, turn_id, terminal_run)
        if isinstance(exc, MoteTimeoutError):
            raise
        raise MoteTimeoutError(f"event stream timed out while waiting for {turn_id}") from exc

    if not done_seen:
        if terminal_run is not None:
            return collect_terminal_result(adapter, session_id, turn_id, terminal_run)
        raise MoteStreamError(f"event stream ended before turn {turn_id} completed")

    trace_obj: dict[str, Any] | None = None
    try:
        for item in adapter.get_traces(session_id):
            if item.get("turn_id") == turn_id:
                trace_obj = item
                break
    except Exception:
        trace_obj = None
    run_obj: dict[str, Any] | None = None
    try:
        run_obj = adapter.get_run(session_id, turn_id)
    except Exception:
        run_obj = None
    final_trace = trace_obj
    return TurnResult(
        session_id=session_id,
        turn_id=turn_id,
        events=events,
        text=text,
        thinking=thinking,
        tool_calls=tool_calls,
        stop_reason=stop_reason
        or str((final_trace or {}).get("stop_reason") or (run_obj or {}).get("stop_reason") or ""),
        steps=steps or int((final_trace or {}).get("steps") or 0),
        duration_ms=duration_ms or int((final_trace or {}).get("duration_ms") or 0),
        usage=usage or dict((final_trace or {}).get("usage") or {}),
        error=error_message or str((final_trace or {}).get("error") or ""),
        trace=final_trace,
        run=run_obj,
    )
