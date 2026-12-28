"""Synchronous client for `mote-gateway` — the multi-tenant cloud control plane."""

from __future__ import annotations

import hashlib
import json
import socket
import time
import urllib.error
import urllib.request
from typing import Any, Callable, Iterator
from urllib.parse import quote, urlencode

from ._sse import iter_sse
from ._stream import TurnResult, run_streamed_turn
from .errors import (
    MoteStreamError,
    convert_http_error,
)

__all__ = ["MoteGatewayClient"]


def _enc(value: str) -> str:
    return quote(value, safe="")


class _GatewayAdapter:
    def __init__(self, client: "MoteGatewayClient", workspace_id: str) -> None:
        self.client = client
        self.wid = workspace_id

    def get_state(self, session_id: str) -> dict[str, Any]:
        return self.client.state(self.wid, session_id)

    def start_prompt(self, session_id: str, prompt: str, options: dict[str, Any]) -> dict[str, Any]:
        return self.client.prompt(
            self.wid,
            session_id,
            prompt,
            wait=bool(options.get("wait", False)),
            output_schema=options.get("output_schema"),
            images=options.get("images"),
            queue_mode=str(options.get("queue_mode") or "reject"),
            idempotency_key=str(options.get("idempotency_key") or ""),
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
        return self.client.stream_events(self.wid, session_id, last_event_id, reconnect=reconnect, timeout=timeout)

    def approve(self, approval_id: str, decision: dict[str, Any]) -> Any:
        return self.client.approve(self.wid, approval_id, decision)

    def answer(self, ask_id: str, response: dict[str, Any]) -> Any:
        return self.client.answer(self.wid, ask_id, response)

    def get_run(self, session_id: str, turn_id: str) -> dict[str, Any]:
        return self.client.run_status(self.wid, session_id, turn_id)

    def get_traces(self, session_id: str) -> list[dict[str, Any]]:
        return self.client.traces(self.wid, session_id)

    def get_messages(self, session_id: str) -> dict[str, Any] | None:
        return self.client.messages(self.wid, session_id)

    def cancel(self, session_id: str) -> Any:
        return self.client.cancel(self.wid, session_id)


class MoteGatewayClient:
    """Connects to a multi-tenant `mote-gateway` deployment over HTTP + SSE.

    Handles Bearer authentication (``register``/``login`` update the token in
    place), tenant workspaces, quota-aware sessions, approvals/questions via
    workspace proxies, and signed object-storage uploads/downloads.
    """

    def __init__(
        self,
        base_url: str = "http://127.0.0.1:8090",
        bearer_token: str = "",
        *,
        timeout: float = 600.0,
        headers: dict[str, str] | None = None,
    ) -> None:
        self.base_url = base_url.rstrip("/")
        self.bearer_token = bearer_token
        self.timeout = timeout
        self.extra_headers = dict(headers or {})

    def __enter__(self) -> "MoteGatewayClient":
        return self

    def __exit__(self, *_: Any) -> None:
        pass

    def close(self) -> None:
        pass

    def _headers(self, *, accept: str = "application/json") -> dict[str, str]:
        headers = {"Content-Type": "application/json", "Accept": accept, **self.extra_headers}
        if self.bearer_token:
            headers["Authorization"] = f"Bearer {self.bearer_token}"
        return headers

    def _absolute(self, url: str) -> str:
        if url.startswith(("http://", "https://")):
            return url
        return self.base_url + (url if url.startswith("/") else "/" + url)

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
        headers: dict[str, str] | None = None,
        idempotency_key: str = "",
        request_id: str = "",
        timeout: float | None = None,
    ) -> Any:
        url = self._absolute(path)
        if query:
            pairs = [(k, str(v)) for k, v in query.items() if v is not None]
            if pairs:
                url += "?" + urlencode(pairs)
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
                return json.loads(content) if content else None
        except urllib.error.HTTPError as exc:
            raise convert_http_error(exc) from None

    def _ws(self, wid: str, action: str = "") -> str:
        base = f"/api/workspaces/{_enc(wid)}"
        return f"{base}/{action}" if action else base

    def _session(self, wid: str, sid: str, action: str = "") -> str:
        base = f"{self._ws(wid, 'sessions')}/{_enc(sid)}"
        return f"{base}/{action}" if action else base

    # ------------------------------------------------------------------
    # Authentication
    # ------------------------------------------------------------------

    def register(self, email: str, password: str, name: str = "", tenant_name: str = "") -> dict[str, Any]:
        result = self._request(
            "POST",
            "/api/auth/register",
            {"email": email, "password": password, "name": name, "tenant_name": tenant_name},
        )
        self.bearer_token = str(result.get("token", ""))
        return result

    def login(self, email: str, password: str) -> dict[str, Any]:
        result = self._request("POST", "/api/auth/login", {"email": email, "password": password})
        self.bearer_token = str(result.get("token", ""))
        return result

    def logout(self) -> None:
        try:
            self._request("POST", "/api/auth/logout", {})
        finally:
            self.bearer_token = ""

    def me(self) -> dict[str, Any]:
        return self._request("GET", "/api/auth/me")

    # ------------------------------------------------------------------
    # Tenants and workspaces
    # ------------------------------------------------------------------

    def list_members(self, tenant_id: str) -> list[dict[str, Any]]:
        return (self._request("GET", f"/api/tenants/{_enc(tenant_id)}/members")).get("members") or []

    def create_member(
        self, tenant_id: str, email: str, password: str, name: str = "", role: str = "member"
    ) -> dict[str, Any]:
        return self._request(
            "POST",
            f"/api/tenants/{_enc(tenant_id)}/members",
            {"email": email, "password": password, "name": name, "role": role},
        )

    def list_workspaces(self, tenant_id: str) -> list[dict[str, Any]]:
        return (self._request("GET", f"/api/tenants/{_enc(tenant_id)}/workspaces")).get("workspaces") or []

    def create_workspace(self, tenant_id: str, name: str, quotas: dict[str, Any] | None = None) -> dict[str, Any]:
        return self._request(
            "POST",
            f"/api/tenants/{_enc(tenant_id)}/workspaces",
            {"name": name, "quotas": quotas or {}},
        )

    def get_workspace(self, workspace_id: str) -> dict[str, Any]:
        return self._request("GET", self._ws(workspace_id))

    def delete_workspace(self, workspace_id: str) -> None:
        self._request("DELETE", self._ws(workspace_id))

    def usage(self, workspace_id: str) -> dict[str, Any]:
        return self._request("GET", self._ws(workspace_id, "usage"))

    # ------------------------------------------------------------------
    # Sessions and turns
    # ------------------------------------------------------------------

    def list_sessions(self, workspace_id: str) -> list[dict[str, Any]]:
        return self._request("GET", self._ws(workspace_id, "sessions")).get("sessions") or []

    def create_session(self, workspace_id: str, title: str = "", *, id: str = "") -> dict[str, Any]:
        body: dict[str, Any] = {"title": title}
        if id:
            body["id"] = id
        return self._request("POST", self._ws(workspace_id, "sessions"), body)

    def delete_session(self, workspace_id: str, session_id: str) -> None:
        self._request("DELETE", self._session(workspace_id, session_id))

    def rename_session(self, workspace_id: str, session_id: str, title: str) -> dict[str, Any]:
        result = self._request("POST", self._session(workspace_id, session_id, "rename"), {"title": title})
        return result.get("session") or result

    def state(self, workspace_id: str, session_id: str) -> dict[str, Any]:
        return self._request("GET", self._session(workspace_id, session_id, "state"))

    def messages(self, workspace_id: str, session_id: str) -> dict[str, Any]:
        return self._request("GET", self._session(workspace_id, session_id, "messages"))

    def traces(self, workspace_id: str, session_id: str) -> list[dict[str, Any]]:
        return self._request("GET", self._session(workspace_id, session_id, "traces")).get("traces") or []

    def queue(self, workspace_id: str, session_id: str) -> dict[str, Any]:
        data = self._request("GET", self._session(workspace_id, session_id, "queue"))
        out: dict[str, Any] = {
            "steering": data.get("steering") or [],
            "followup": data.get("followup") or [],
        }
        if isinstance(data.get("revision"), int):
            out["revision"] = data["revision"]
        return out

    def run_status(self, workspace_id: str, session_id: str, turn_id: str) -> dict[str, Any]:
        return self._request(
            "GET",
            self._session(workspace_id, session_id, "runs/" + _enc(turn_id)),
        )

    def prompt(
        self,
        workspace_id: str,
        session_id: str,
        prompt: str,
        wait: bool = False,
        output_schema: Any = None,
        *,
        images: list[dict[str, Any]] | None = None,
        queue_mode: str = "reject",
        idempotency_key: str = "",
        request_id: str = "",
    ) -> dict[str, Any]:
        body: dict[str, Any] = {
            "prompt": prompt,
            "wait": wait,
            "queue_mode": queue_mode,
            "output_schema": output_schema,
        }
        if images:
            body["images"] = images
        return self._request(
            "POST",
            self._session(workspace_id, session_id, "prompt"),
            body,
            idempotency_key=idempotency_key,
            request_id=request_id,
        )

    def cancel(self, workspace_id: str, session_id: str) -> dict[str, Any]:
        return self._request("POST", self._session(workspace_id, session_id, "cancel"), {})

    def steer(self, workspace_id: str, session_id: str, instruction: str) -> dict[str, Any]:
        return self._request(
            "POST",
            self._session(workspace_id, session_id, "steer"),
            {"instruction": instruction},
        )

    def compact(self, workspace_id: str, session_id: str) -> dict[str, Any]:
        return self._request("POST", self._session(workspace_id, session_id, "compact"), {})

    def fork(
        self,
        workspace_id: str,
        session_id: str,
        message_id: str = "",
        title: str = "",
    ) -> dict[str, Any]:
        return self._request(
            "POST",
            self._session(workspace_id, session_id, "fork"),
            {"message_id": message_id, "title": title},
        )

    def rewind(self, workspace_id: str, session_id: str, message_id: str) -> dict[str, Any]:
        return self._request(
            "POST",
            self._session(workspace_id, session_id, "rewind"),
            {"message_id": message_id},
        )

    def approve(
        self,
        workspace_id: str,
        approval_id: str,
        approved: bool | dict[str, Any],
        always_allow: bool = False,
        reason: str = "",
    ) -> dict[str, Any]:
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
        return self._request("POST", f"{self._ws(workspace_id, 'approvals')}/{_enc(approval_id)}", body)

    def answer(self, workspace_id: str, ask_id: str, answer: str | dict[str, Any]) -> dict[str, Any]:
        body = {"answer": answer} if isinstance(answer, str) else dict(answer)
        return self._request("POST", f"{self._ws(workspace_id, 'asks')}/{_enc(ask_id)}", body)

    # ------------------------------------------------------------------
    # Event streaming and high-level run
    # ------------------------------------------------------------------

    def stream_events(
        self,
        workspace_id: str,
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
        cursor = str(last_event_id) if last_event_id not in ("", None) else ""
        attempts = 0
        read_timeout = self.timeout if timeout is None else timeout
        while True:
            url = self._absolute(self._session(workspace_id, session_id, "events"))
            headers = self._headers(accept="text/event-stream")
            headers.pop("Content-Type", None)
            if cursor:
                headers["Last-Event-ID"] = cursor
            error: Exception | None = None
            try:
                req = urllib.request.Request(url, headers=headers, method="GET")
                with urllib.request.urlopen(req, timeout=read_timeout) as resp:
                    for message in iter_sse(resp):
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
                on_reconnect({"attempt": attempts, "delay": delay, "last_event_id": cursor, "error": error})
            time.sleep(delay)

    def run(
        self,
        workspace_id: str,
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
        return run_streamed_turn(
            _GatewayAdapter(self, workspace_id),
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

    # ------------------------------------------------------------------
    # Files and signed object URLs
    # ------------------------------------------------------------------

    def upload(self, workspace_id: str, session_id: str, name: str, content: bytes) -> dict[str, Any]:
        return self._request(
            "POST",
            self._session(workspace_id, session_id, "uploads") + "?" + urlencode({"name": name}),
            data=content,
            content_type="application/octet-stream",
        )

    def init_upload(self, workspace_id: str, session_id: str, name: str, size: int, sha256: str) -> dict[str, Any]:
        return self._request(
            "POST",
            self._session(workspace_id, session_id, "uploads/init"),
            {"name": name, "size": size, "sha256": sha256},
        )

    def put_upload(self, upload_url: str, content: bytes) -> dict[str, Any]:
        url = self._absolute(upload_url)
        req = urllib.request.Request(
            url,
            data=content,
            headers={"Content-Type": "application/octet-stream"},
            method="PUT",
        )
        try:
            with urllib.request.urlopen(req, timeout=self.timeout) as resp:
                return json.loads(resp.read().decode("utf-8"))
        except urllib.error.HTTPError as exc:
            raise convert_http_error(exc) from None

    def complete_upload(self, workspace_id: str, session_id: str, file_id: str) -> dict[str, Any]:
        return self._request(
            "POST",
            self._session(workspace_id, session_id, f"uploads/{_enc(file_id)}/complete"),
            {},
        )

    def upload_signed(
        self,
        workspace_id: str,
        session_id: str,
        name: str,
        content: bytes,
        sha256: str = "",
    ) -> dict[str, Any]:
        data = content if isinstance(content, bytes) else str(content).encode("utf-8")
        digest = sha256 or hashlib.sha256(data).hexdigest()
        init = self.init_upload(workspace_id, session_id, name, len(data), digest)
        self.put_upload(str(init["upload_url"]), data)
        return self.complete_upload(workspace_id, session_id, str(init["id"]))

    def artifacts(self, workspace_id: str, session_id: str) -> list[dict[str, Any]]:
        return self._request("GET", self._session(workspace_id, session_id, "artifacts")).get("artifacts") or []

    def download_artifact(self, workspace_id: str, session_id: str, artifact_id: str) -> bytes:
        return self._request(
            "GET",
            self._session(workspace_id, session_id, "artifacts/" + _enc(artifact_id)),
            raw=True,
        )

    def download_url(self, workspace_id: str, file_id: str) -> dict[str, Any]:
        return self._request("POST", f"{self._ws(workspace_id, 'files')}/{_enc(file_id)}/download-url", {})

    def download_signed(self, url_or_path: str) -> bytes:
        url = self._absolute(url_or_path)
        req = urllib.request.Request(url, method="GET")
        try:
            with urllib.request.urlopen(req, timeout=self.timeout) as resp:
                return resp.read()
        except urllib.error.HTTPError as exc:
            raise convert_http_error(exc) from None
