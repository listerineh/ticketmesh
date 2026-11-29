"""ConfirmHold / ReleaseHold from the saga's point of view, without sockets."""

import uuid
from typing import Any

import grpc
import httpx
import pytest
from ticketmesh.inventory.v1 import inventory_pb2

from orders.errors import DependencyUnavailableError
from orders.inventory import GrpcInventory
from orders.tokens import ServiceTokenProvider

HOLD = uuid.uuid4()


def rpc_error(code: grpc.StatusCode, details: str = "") -> grpc.aio.AioRpcError:
    return grpc.aio.AioRpcError(code, grpc.aio.Metadata(), grpc.aio.Metadata(), details)


class Stub:
    """Each method pops its next scripted answer: an exception or a response."""

    def __init__(self, **script: list[Any]) -> None:
        self.script = script
        self.calls: list[str] = []

    async def _answer(self, name: str, request: Any) -> Any:
        self.calls.append(name)
        answer = self.script[name].pop(0)
        if isinstance(answer, Exception):
            raise answer
        return answer

    async def ConfirmHold(self, request: Any, timeout: float, metadata: Any) -> Any:  # noqa: ASYNC109 - gRPC stub signature
        assert request.hold_id == str(HOLD)
        return await self._answer("ConfirmHold", request)

    async def ReleaseHold(self, request: Any, timeout: float, metadata: Any) -> Any:  # noqa: ASYNC109
        assert request.buyer_id == "buyer-1"
        return await self._answer("ReleaseHold", request)

    async def GetHold(self, request: Any, timeout: float, metadata: Any) -> Any:  # noqa: ASYNC109
        return await self._answer("GetHold", request)


def client(stub: Stub) -> GrpcInventory:
    tokens = ServiceTokenProvider(
        httpx.AsyncClient(
            transport=httpx.MockTransport(lambda _: httpx.Response(200, json={"access_token": "t", "expires_in": 300}))
        ),
        "http://auth/token",
        "orders",
        "s",
    )
    c = GrpcInventory.__new__(GrpcInventory)
    c._stub = stub  # type: ignore[assignment]
    c._tokens = tokens
    c._deadline = 2.0
    return c


def hold_with(status: int) -> inventory_pb2.GetHoldResponse:
    return inventory_pb2.GetHoldResponse(hold=inventory_pb2.Hold(hold_id=str(HOLD), status=status))


async def confirm(stub: Stub) -> bool:
    return await client(stub).confirm_hold(hold_id=HOLD, buyer_id="buyer-1")


async def test_confirm_ok() -> None:
    stub = Stub(ConfirmHold=[inventory_pb2.ConfirmHoldResponse()])
    assert await confirm(stub) is True and stub.calls == ["ConfirmHold"]


async def test_confirm_again_after_our_own_earlier_confirm_is_success() -> None:
    stub = Stub(
        ConfirmHold=[rpc_error(grpc.StatusCode.FAILED_PRECONDITION, "hold is not active")],
        GetHold=[hold_with(inventory_pb2.HOLD_STATUS_CONFIRMED)],
    )
    assert await confirm(stub) is True and stub.calls == ["ConfirmHold", "GetHold"]


@pytest.mark.parametrize("status", [inventory_pb2.HOLD_STATUS_EXPIRED, inventory_pb2.HOLD_STATUS_RELEASED])
async def test_lapsed_hold_is_not_confirmed(status: int) -> None:
    stub = Stub(
        ConfirmHold=[rpc_error(grpc.StatusCode.FAILED_PRECONDITION, "hold expired and lost its seats")],
        GetHold=[hold_with(status)],
    )
    assert await confirm(stub) is False


async def test_confirm_transient_and_unexpected_errors() -> None:
    with pytest.raises(DependencyUnavailableError):
        await confirm(Stub(ConfirmHold=[rpc_error(grpc.StatusCode.UNAVAILABLE)]))
    with pytest.raises(RuntimeError, match="NOT_FOUND"):
        await confirm(Stub(ConfirmHold=[rpc_error(grpc.StatusCode.NOT_FOUND, "hold not found")]))


async def test_release_of_an_inactive_hold_is_fine() -> None:
    stub = Stub(ReleaseHold=[inventory_pb2.ReleaseHoldResponse(), rpc_error(grpc.StatusCode.FAILED_PRECONDITION)])
    c = client(stub)
    await c.release_hold(hold_id=HOLD, buyer_id="buyer-1")
    await c.release_hold(hold_id=HOLD, buyer_id="buyer-1")
    with pytest.raises(DependencyUnavailableError):
        await client(Stub(ReleaseHold=[rpc_error(grpc.StatusCode.DEADLINE_EXCEEDED)])).release_hold(
            hold_id=HOLD, buyer_id="buyer-1"
        )
