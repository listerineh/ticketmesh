"""The request deadline set by the gateway (X-Request-Deadline, Unix ms).

The API middleware stores it per request in a ContextVar; outbound calls
size their timeouts with budget(), so orders never keeps inventory busy for
a client that has already given up. Work without a request (the payment
saga, the sweeper) has no deadline and uses its own defaults.
"""

import time
from collections.abc import Awaitable, Callable, MutableMapping
from contextvars import ContextVar
from typing import Any

HEADER = b"x-request-deadline"

_deadline: ContextVar[float | None] = ContextVar("request_deadline", default=None)


def budget(default_s: float, now: Callable[[], float] = time.time) -> float:
    """Seconds an outbound call may take: the default, or less if the
    request's deadline is nearer. Zero or negative means it already passed."""
    d = _deadline.get()
    return default_s if d is None else min(default_s, d - now())


def parse(raw: bytes | None) -> float | None:
    if not raw:
        return None
    try:
        ms = int(raw)
    except ValueError:
        return None
    return ms / 1000 if ms > 0 else None


Scope = MutableMapping[str, Any]
ASGIApp = Callable[[Scope, Callable[[], Awaitable[Any]], Callable[[Any], Awaitable[None]]], Awaitable[None]]


class DeadlineMiddleware:
    """Pure ASGI (not BaseHTTPMiddleware), so the ContextVar is set in the
    same context the endpoint runs in."""

    def __init__(self, app: ASGIApp) -> None:
        self.app = app

    async def __call__(
        self, scope: Scope, receive: Callable[[], Awaitable[Any]], send: Callable[[Any], Awaitable[None]]
    ) -> None:
        if scope["type"] != "http":
            await self.app(scope, receive, send)
            return
        raw = dict(scope.get("headers") or []).get(HEADER)
        token = _deadline.set(parse(raw))
        try:
            await self.app(scope, receive, send)
        finally:
            _deadline.reset(token)
