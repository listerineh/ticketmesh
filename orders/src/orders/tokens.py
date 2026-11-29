"""Service token for calling other services (OAuth 2.0 client_credentials)."""

import asyncio
import time
from collections.abc import Callable

import httpx

from orders.errors import DependencyUnavailableError

# Refresh this long before expiry, so a token never expires mid-flight.
REFRESH_MARGIN_S = 30.0


class ServiceTokenProvider:
    """Fetches and caches the orders service token.

    The lock matters: when the cached token lapses under load, the first
    caller refreshes it and every concurrent caller waits for that one
    request instead of each hitting the auth service.
    """

    def __init__(
        self,
        http: httpx.AsyncClient,
        token_url: str,
        client_id: str,
        client_secret: str,
        clock: Callable[[], float] = time.monotonic,
    ) -> None:
        self._http = http
        self._url = token_url
        self._auth = httpx.BasicAuth(client_id, client_secret)
        self._clock = clock
        self._lock = asyncio.Lock()
        self._token: str | None = None
        self._expires_at = 0.0

    async def get(self) -> str:
        if self._token and self._clock() < self._expires_at - REFRESH_MARGIN_S:
            return self._token
        async with self._lock:
            # Another caller may have refreshed while we waited.
            if self._token and self._clock() < self._expires_at - REFRESH_MARGIN_S:
                return self._token
            await self._refresh()
            assert self._token is not None
            return self._token

    def invalidate(self) -> None:
        """Drop the cached token (e.g. after the callee rejected it)."""
        self._token = None

    async def _refresh(self) -> None:
        try:
            resp = await self._http.post(
                self._url, data={"grant_type": "client_credentials"}, auth=self._auth, timeout=3.0
            )
        except httpx.HTTPError as exc:
            raise DependencyUnavailableError(f"auth unreachable: {exc.__class__.__name__}") from exc
        if resp.status_code != 200:
            # 401 here is a deployment error (wrong secret), not something a
            # retry fixes; still surfaced as unavailable so callers back off.
            raise DependencyUnavailableError(f"auth refused the client: {resp.status_code}")
        body = resp.json()
        self._token = str(body["access_token"])
        self._expires_at = self._clock() + float(body["expires_in"])
