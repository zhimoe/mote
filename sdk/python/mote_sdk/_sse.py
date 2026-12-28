"""Dependency-free Server-Sent Events parsing helpers."""

from __future__ import annotations

from dataclasses import dataclass
import time
from typing import AsyncIterable, AsyncIterator, Iterable, Iterator

from .errors import MoteTimeoutError


@dataclass
class SSEMessage:
    id: str | None
    event: str | None
    data: str
    retry: int | None


def iter_sse(lines: Iterable[bytes | str], *, deadline: float | None = None) -> Iterator[SSEMessage]:
    """Parse SSE lines into messages, preserving multi-line data and last id."""
    data_lines: list[str] = []
    event_name: str | None = None
    last_id: str | None = None
    retry: int | None = None
    for raw in lines:
        if deadline is not None and time.monotonic() >= deadline:
            raise MoteTimeoutError("SSE stream timed out")
        if isinstance(raw, (bytes, bytearray)):
            line = raw.decode("utf-8", errors="replace")
        else:
            line = raw
        line = line.rstrip("\r\n")
        if line == "":
            if data_lines:
                yield SSEMessage(last_id, event_name, "\n".join(data_lines), retry)
                data_lines = []
            event_name = None
            continue
        if line.startswith(":"):
            continue
        field, sep, value = line.partition(":")
        if sep and value.startswith(" "):
            value = value[1:]
        if field == "data":
            data_lines.append(value)
        elif field == "event":
            event_name = value
        elif field == "id":
            if "\0" not in value:
                last_id = value
        elif field == "retry":
            if value.isdigit():
                retry = int(value)
    if data_lines:
        yield SSEMessage(last_id, event_name, "\n".join(data_lines), retry)


async def aiter_sse(lines: AsyncIterable[str]) -> AsyncIterator[SSEMessage]:
    """Async variant of :func:`iter_sse` for httpx `aiter_lines()` streams."""
    data_lines: list[str] = []
    event_name: str | None = None
    last_id: str | None = None
    retry: int | None = None
    async for raw in lines:
        line = raw.rstrip("\r\n")
        if line == "":
            if data_lines:
                yield SSEMessage(last_id, event_name, "\n".join(data_lines), retry)
                data_lines = []
            event_name = None
            continue
        if line.startswith(":"):
            continue
        field, sep, value = line.partition(":")
        if sep and value.startswith(" "):
            value = value[1:]
        if field == "data":
            data_lines.append(value)
        elif field == "event":
            event_name = value
        elif field == "id":
            if "\0" not in value:
                last_id = value
        elif field == "retry":
            if value.isdigit():
                retry = int(value)
    if data_lines:
        yield SSEMessage(last_id, event_name, "\n".join(data_lines), retry)
