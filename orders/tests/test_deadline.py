"""The gateway's deadline reaches orders and caps its gRPC timeouts."""

import asyncio
from typing import Any

import httpx
import pytest
from fastapi import FastAPI

from orders import deadline
from orders.deadline import DeadlineMiddleware
from orders.errors import DependencyUnavailableError
from orders.inventory import GrpcInventory


@pytest.mark.parametrize(
    ("raw", "want"), [(b"1795000000000", 1795000000.0), (b"", None), (b"soon", None), (b"-5", None)]
)
def test_parse(raw: bytes, want: float | None) -> None:
    assert deadline.parse(raw) == want


async def test_middleware_sets_the_deadline_per_request_only() -> None:
    seen: list[float] = []
    app = FastAPI()
    app.add_middleware(DeadlineMiddleware)

    @app.get("/budget")
    async def _budget() -> dict[str, float]:
        seen.append(deadline.budget(30.0, now=lambda: 1_000.0))
        return {}

    async with httpx.AsyncClient(transport=httpx.ASGITransport(app=app), base_url="http://o") as c:
        await c.get("/budget", headers={"X-Request-Deadline": "1001500"})  # 1.5 s after "now"
        await c.get("/budget")
    assert seen == [1.5, 30.0]
    assert deadline.budget(30.0) == 30.0, "outside a request there is no deadline"


class RecordingStub:
    def __init__(self) -> None:
        self.timeouts: list[float] = []

    async def ConfirmHold(self, request: Any, timeout: float, metadata: Any) -> Any:  # noqa: ASYNC109 - gRPC stub signature
        self.timeouts.append(timeout)
        return object()


class Tokens:
    async def get(self) -> str:
        return "t"

    def invalidate(self) -> None:
        pass


def client(stub: RecordingStub) -> GrpcInventory:
    c = GrpcInventory.__new__(GrpcInventory)
    c._stub = stub  # type: ignore[assignment]
    c._tokens = Tokens()  # type: ignore[assignment]
    c._deadline = 2.0
    return c


async def run_with_deadline(at: float | None, coro: Any) -> Any:
    async def inner() -> Any:
        deadline._deadline.set(at)
        return await coro

    return await asyncio.create_task(inner())  # its own context copy


async def test_grpc_timeout_is_the_smaller_of_ours_and_the_requests() -> None:
    import time
    import uuid

    stub = RecordingStub()
    inv = client(stub)
    await run_with_deadline(None, inv._rpc("ConfirmHold", object()))
    await run_with_deadline(time.time() + 0.5, inv._rpc("ConfirmHold", object()))
    assert stub.timeouts[0] == 2.0
    assert 0 < stub.timeouts[1] <= 0.5

    with pytest.raises(DependencyUnavailableError, match="deadline"):
        await run_with_deadline(time.time() - 1, inv.confirm_hold(hold_id=uuid.uuid4(), buyer_id="b"))
    assert len(stub.timeouts) == 2, "a passed deadline must not call inventory at all"
