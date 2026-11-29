import asyncio

import httpx
import pytest

from orders.errors import DependencyUnavailableError
from orders.tokens import ServiceTokenProvider


class Clock:
    def __init__(self) -> None:
        self.t = 1000.0

    def __call__(self) -> float:
        return self.t


def provider(handler: httpx.MockTransport, clock: Clock) -> ServiceTokenProvider:
    return ServiceTokenProvider(
        httpx.AsyncClient(transport=handler), "http://auth/v1/auth/token", "orders", "s3cret", clock=clock
    )


async def test_caches_until_close_to_expiry_and_uses_basic_auth() -> None:
    seen: list[httpx.Request] = []

    def issue(req: httpx.Request) -> httpx.Response:
        seen.append(req)
        return httpx.Response(200, json={"access_token": f"t{len(seen)}", "expires_in": 300})

    clock = Clock()
    p = provider(httpx.MockTransport(issue), clock)
    assert await p.get() == "t1"
    clock.t += 260  # 40 s left: still valid
    assert await p.get() == "t1"
    clock.t += 15  # 25 s left: inside the 30 s refresh margin
    assert await p.get() == "t2"

    req = seen[0]
    assert req.headers["authorization"].startswith("Basic ")
    assert req.headers["content-type"] == "application/x-www-form-urlencoded"
    assert req.content == b"grant_type=client_credentials"


async def test_concurrent_callers_share_one_refresh() -> None:
    calls = 0

    async def slow(req: httpx.Request) -> httpx.Response:
        nonlocal calls
        calls += 1
        await asyncio.sleep(0.05)
        return httpx.Response(200, json={"access_token": "t", "expires_in": 300})

    p = provider(httpx.MockTransport(slow), Clock())
    tokens = await asyncio.gather(*(p.get() for _ in range(50)))
    assert set(tokens) == {"t"}
    assert calls == 1, f"50 concurrent callers made {calls} token requests"


@pytest.mark.parametrize("response", [httpx.Response(401, json={"error": "invalid_client"}), None])
async def test_failures_surface_as_unavailable(response: httpx.Response | None) -> None:
    def handler(req: httpx.Request) -> httpx.Response:
        if response is None:
            raise httpx.ConnectError("refused", request=req)
        return response

    with pytest.raises(DependencyUnavailableError):
        await provider(httpx.MockTransport(handler), Clock()).get()
