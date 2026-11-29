"""GrpcInventory error handling without sockets: a stub raises the exact
AioRpcError (code + trailers) inventory would send."""

import uuid
from typing import Any

import grpc
import httpx
import pytest
from google.rpc import code_pb2, error_details_pb2, status_pb2

from orders.errors import (
    DependencyUnavailableError,
    EventNotFoundError,
    IdempotencyKeyReusedError,
    SeatsUnavailableError,
)
from orders.inventory import GrpcInventory
from orders.tokens import ServiceTokenProvider


def rpc_error(
    code: grpc.StatusCode, details: str = "", trailing: tuple[tuple[str, Any], ...] = ()
) -> grpc.aio.AioRpcError:
    return grpc.aio.AioRpcError(code, grpc.aio.Metadata(), grpc.aio.Metadata(*trailing), details)


def seats_taken(*seats: str) -> grpc.aio.AioRpcError:
    pf = error_details_pb2.PreconditionFailure(
        violations=[error_details_pb2.PreconditionFailure.Violation(type="SEAT_UNAVAILABLE", subject=s) for s in seats]
    )
    st = status_pb2.Status(code=code_pb2.FAILED_PRECONDITION, message="some seats are not available")
    st.details.add().Pack(pf)
    return rpc_error(
        grpc.StatusCode.FAILED_PRECONDITION, st.message, (("grpc-status-details-bin", st.SerializeToString()),)
    )


class FakeStub:
    def __init__(self, *errors: grpc.aio.AioRpcError) -> None:
        self.errors = list(errors)
        self.auth: list[str] = []

    async def HoldSeats(self, request: Any, timeout: float, metadata: Any) -> Any:  # noqa: ASYNC109 - gRPC stub signature
        self.auth.append(dict(metadata)["authorization"])
        if self.errors:
            raise self.errors.pop(0)
        raise AssertionError("success path is covered by the wire test")


def client(stub: FakeStub) -> GrpcInventory:
    n = {"i": 0}

    def issue(_: httpx.Request) -> httpx.Response:
        n["i"] += 1
        return httpx.Response(200, json={"access_token": f"t{n['i']}", "expires_in": 300})

    tokens = ServiceTokenProvider(
        httpx.AsyncClient(transport=httpx.MockTransport(issue)), "http://auth/token", "orders", "s"
    )
    c = GrpcInventory.__new__(GrpcInventory)
    c._stub = stub  # type: ignore[assignment]
    c._tokens = tokens
    c._deadline = 2.0
    return c


async def call(c: GrpcInventory) -> object:
    return await c.hold_seats(
        event_id=uuid.uuid4(), buyer_id="b", seat_ids=["main-A-1", "main-A-2"], idempotency_key="order-1234"
    )


async def test_unavailable_seats_are_read_from_status_details() -> None:
    with pytest.raises(SeatsUnavailableError) as exc:
        await call(client(FakeStub(seats_taken("main-A-2"))))
    assert exc.value.seats == ["main-A-2"]


async def test_precondition_without_details_blames_every_requested_seat() -> None:
    with pytest.raises(SeatsUnavailableError) as exc:
        await call(client(FakeStub(rpc_error(grpc.StatusCode.FAILED_PRECONDITION, "taken"))))
    assert exc.value.seats == ["main-A-1", "main-A-2"]


@pytest.mark.parametrize(
    ("code", "error"),
    [
        (grpc.StatusCode.NOT_FOUND, EventNotFoundError),
        (grpc.StatusCode.ALREADY_EXISTS, IdempotencyKeyReusedError),
        (grpc.StatusCode.UNAVAILABLE, DependencyUnavailableError),
        (grpc.StatusCode.DEADLINE_EXCEEDED, DependencyUnavailableError),
        (grpc.StatusCode.PERMISSION_DENIED, RuntimeError),  # misconfiguration: loud, not a silent retry
    ],
)
async def test_status_codes_map_to_domain_errors(code: grpc.StatusCode, error: type[Exception]) -> None:
    with pytest.raises(error):
        await call(client(FakeStub(rpc_error(code))))


async def test_a_fresh_token_rejected_again_is_a_loud_configuration_error() -> None:
    stub = FakeStub(
        rpc_error(grpc.StatusCode.UNAUTHENTICATED), rpc_error(grpc.StatusCode.UNAUTHENTICATED, "invalid token")
    )
    with pytest.raises(RuntimeError, match="UNAUTHENTICATED"):
        await call(client(stub))
    assert stub.auth == ["Bearer t1", "Bearer t2"]  # exactly one refresh, then stop
