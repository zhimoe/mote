"""Typed exceptions shared by the Python SDK transports."""

from __future__ import annotations

from email.message import Message
import io
import json
from typing import Any
from urllib.error import HTTPError


class MoteError(Exception):
    """Base class for SDK errors."""

    def __init__(self, message: str, *, code: str = "") -> None:
        super().__init__(message)
        self.error_code = code


class MoteHTTPError(HTTPError, MoteError):
    """Non-2xx response from `mote serve`, the gateway, or a signed object URL.

    Subclasses :class:`urllib.error.HTTPError` so existing callers that catch
    ``HTTPError`` and inspect ``.code`` keep working. ``.body`` holds the parsed
    JSON payload (or a dict wrapping plain text), ``.server_message`` is the
    server-provided message, and ``.error_code`` is the gateway/API code field.
    """

    def __init__(
        self,
        url: str,
        code: int,
        message: str,
        headers: Any = None,
        body: Any = None,
        raw: bytes = b"",
    ) -> None:
        if isinstance(headers, Message):
            hdrs = headers
        else:
            hdrs = Message()
            if isinstance(headers, dict):
                for k, v in headers.items():
                    hdrs[str(k)] = str(v)
        fp: io.BytesIO | None = io.BytesIO(raw) if raw else None
        HTTPError.__init__(self, url, code, message, hdrs, fp)
        self.url = url
        self.body = body
        self.server_message = message
        self.request_id = _header(headers, "x-request-id")
        self.retry_after = _header(headers, "retry-after")
        self.error_code = str(body.get("code", "")) if isinstance(body, dict) else ""


class MoteRPCError(MoteError, RuntimeError):
    """JSON-RPC error returned by `mote rpc`."""

    def __init__(self, message: str, *, rpc_code: int = -32000, data: Any = None) -> None:
        MoteError.__init__(self, message, code=f"rpc_{rpc_code}")
        self.rpc_code = rpc_code
        self.data = data


class MoteStreamError(MoteError):
    """An SSE stream failed, ended early, or requested a resync."""

    def __init__(self, message: str, *, code: str = "", resync_required: bool = False) -> None:
        super().__init__(message, code=code)
        self.resync_required = resync_required


class MoteTimeoutError(TimeoutError, MoteError):
    """A request or stream exceeded its configured timeout."""

    def __init__(self, message: str) -> None:
        TimeoutError.__init__(self, message)
        self.error_code = "timeout"


class MoteProcessError(MoteError, RuntimeError):
    """The `mote rpc` child process exited, closed, or failed to start."""


def _header(headers: Any, name: str) -> str | None:
    if headers is None:
        return None
    try:
        value = headers.get(name)
    except Exception:
        value = None
    if value is None:
        try:
            value = headers.get(name.lower())
        except Exception:
            value = None
    return str(value) if value is not None else None


def parse_error_body(raw: bytes) -> Any:
    if not raw:
        return None
    text = raw.decode("utf-8", errors="replace")
    try:
        return json.loads(text)
    except json.JSONDecodeError:
        return {"error": text}


def http_error(url: str, status: int, headers: Any, raw: bytes) -> MoteHTTPError:
    body = parse_error_body(raw)
    message = ""
    if isinstance(body, dict):
        error = body.get("error")
        if isinstance(error, str):
            message = error
        elif error is not None:
            message = str(error)
    if not message:
        message = f"HTTP {status}"
    return MoteHTTPError(url, status, message, headers, body, raw)


def convert_http_error(exc: HTTPError) -> MoteHTTPError:
    raw = b""
    try:
        raw = exc.read()
    except Exception:
        raw = b""
    finally:
        try:
            exc.close()
        except Exception:
            pass
    headers = getattr(exc, "hdrs", None) or getattr(exc, "headers", None)
    url = getattr(exc, "url", "") or getattr(exc, "filename", "")
    message = str(getattr(exc, "reason", "") or f"HTTP {exc.code}")
    converted = http_error(url, exc.code, headers, raw)
    if not converted.body and message:
        converted.server_message = message
        converted.msg = message
    return converted
