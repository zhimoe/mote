"""Mote Python SDK — embed the Mote agent runtime in Python apps and services."""

from ._stream import ApprovalDecision, TurnResult
from .async_client import AsyncMoteHTTPClient
from .client import MoteHTTPClient, MoteSubprocessClient
from .errors import (
    MoteError,
    MoteHTTPError,
    MoteProcessError,
    MoteRPCError,
    MoteStreamError,
    MoteTimeoutError,
)
from .gateway import MoteGatewayClient

__version__ = "2.4.2"

__all__ = [
    "AsyncMoteHTTPClient",
    "ApprovalDecision",
    "MoteError",
    "MoteGatewayClient",
    "MoteHTTPClient",
    "MoteHTTPError",
    "MoteProcessError",
    "MoteRPCError",
    "MoteStreamError",
    "MoteSubprocessClient",
    "MoteTimeoutError",
    "TurnResult",
]
