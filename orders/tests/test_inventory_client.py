"""Client side of the inventory gRPC contract.

A real grpc.aio server, generated from the same .proto, plays inventory and
answers the way the Go server does (status codes and google.rpc details).
The Go side has the matching server-side tests in inventory/internal/grpcapi.
"""

import uuid
from collections.abc import AsyncIterator
from datetime import UTC, datetime

import grpc
import httpx
import pytest
from google.protobuf.timestamp_pb2 import Timestamp
from google.rpc import code_pb2, error_details_pb2, status_pb2
from grpc_status import rpc_status
from ticketmesh.inventory.v1 import inventory_pb2, inventory_pb2_grpc

from orders.errors import (
    DependencyUnavailableError,
    EventNotFoundError,
    IdempotencyKeyReusedError,
    SeatsUnavailableError,
)
from orders.inventory import GrpcInventory, HeldZone
from orders.tokens import ServiceTokenProvider

# Real sockets: a grpc.aio server on loopback. Runs locally and in CI.
pytestmark = pytest.mark.wire

EVENT = uuid.UUID("7c9e6679-7425-40de-944b-e07fc1f90ae7")
HOLD = "0b8f5c1e-2f4a-4d7e-9c3b-6a1d2e3f4a5b"


class FakeInventory(inventory_pb2_grpc.InventoryServiceServicer):
    def __init__(self) -> None:
        self.mode = "ok"
        self.seen_auth: list[str] = []
        self.seen: inventory_pb2.HoldSeatsRequest | None = None
        self.seen_get: inventory_pb2.GetHoldRequest | None = None

    async def HoldSeats(self, request, context):  # type: ignore[no-untyped-def]
        self.seen = request
        self.seen_auth.append(dict(context.invocation_metadata()).get("authorization", ""))
        if self.mode == "taken":
            pf = error_details_pb2.PreconditionFailure(
                violations=[
                    error_details_pb2.PreconditionFailure.Violation(type="SEAT_UNAVAILABLE", subject="main-A-2")
                ]
            )
            st = status_pb2.Status(code=code_pb2.FAILED_PRECONDITION, message="some seats are not available")
            st.details.add().Pack(pf)
            await context.abort_with_status(rpc_status.to_status(st))
        if self.mode == "not_found":
            await context.abort(grpc.StatusCode.NOT_FOUND, "event has no inventory")
        if self.mode == "reused":
            await context.abort(grpc.StatusCode.ALREADY_EXISTS, "idempotency key was used for a different request")
        if self.mode == "down":
            await context.abort(grpc.StatusCode.UNAVAILABLE, "database down")
        if self.mode == "unauth_once" and len(self.seen_auth) == 1:
            await context.abort(grpc.StatusCode.UNAUTHENTICATED, "invalid token")
        ts = Timestamp()
        ts.FromDatetime(datetime(2027, 1, 1, 12, 10, tzinfo=UTC))
        return inventory_pb2.HoldSeatsResponse(
            hold=inventory_pb2.Hold(
                hold_id=HOLD,
                event_id=request.event_id,
                buyer_id=request.buyer_id,
                seats=[inventory_pb2.HeldSeat(seat_id=s, price_cents=5000) for s in request.seat_ids],
                status=inventory_pb2.HOLD_STATUS_HELD,
                expires_at=ts,
                currency="USD",
                total_cents=5000 * len(request.seat_ids),
            )
        )

    async def GetHold(self, request, context):  # type: ignore[no-untyped-def]
        self.seen_get = request
        if self.mode == "not_found":
            await context.abort(grpc.StatusCode.NOT_FOUND, "hold not found")
        if self.mode == "down":
            await context.abort(grpc.StatusCode.UNAVAILABLE, "database down")
        ts = Timestamp()
        ts.FromDatetime(datetime(2027, 1, 1, 12, 10, tzinfo=UTC))
        return inventory_pb2.GetHoldResponse(
            hold=inventory_pb2.Hold(
                hold_id=request.hold_id,
                event_id=str(EVENT),
                buyer_id=request.buyer_id,
                seats=[inventory_pb2.HeldSeat(seat_id=s, price_cents=5000) for s in ("main-A-1", "main-A-2")],
                status=inventory_pb2.HOLD_STATUS_EXPIRED if self.mode == "expired" else inventory_pb2.HOLD_STATUS_HELD,
                expires_at=ts,
                currency="USD",
                total_cents=10000 + 3 * 1500,
                zones=[inventory_pb2.HeldZone(zone_id="pista", quantity=3, price_cents=1500)],
            )
        )


@pytest.fixture
async def env() -> AsyncIterator[tuple[FakeInventory, GrpcInventory]]:
    fake = FakeInventory()
    server = grpc.aio.server()
    inventory_pb2_grpc.add_InventoryServiceServicer_to_server(fake, server)
    port = server.add_insecure_port("127.0.0.1:0")
    await server.start()

    calls = {"n": 0}

    def issue(_: httpx.Request) -> httpx.Response:
        calls["n"] += 1
        return httpx.Response(
            200, json={"access_token": f"token-{calls['n']}", "token_type": "Bearer", "expires_in": 300}
        )

    http = httpx.AsyncClient(transport=httpx.MockTransport(issue))
    tokens = ServiceTokenProvider(http, "http://auth/v1/auth/token", "orders", "secret")
    # No proxy for loopback: some environments set grpc_proxy globally.
    channel = grpc.aio.insecure_channel(f"127.0.0.1:{port}", options=[("grpc.enable_http_proxy", 0)])
    yield fake, GrpcInventory(channel, tokens, deadline_s=2.0)
    await channel.close()
    await http.aclose()
    await server.stop(None)


async def hold(client: GrpcInventory) -> object:
    return await client.hold_seats(
        event_id=EVENT, buyer_id="buyer-1", seat_ids=["main-A-1", "main-A-2"], idempotency_key="order-123456"
    )


async def test_hold_maps_the_response(env: tuple[FakeInventory, GrpcInventory]) -> None:
    fake, client = env
    held = await hold(client)
    assert held.hold_id == uuid.UUID(HOLD)  # type: ignore[attr-defined]
    assert held.total_cents == 10000 and held.currency == "USD"  # type: ignore[attr-defined]
    assert held.expires_at == datetime(2027, 1, 1, 12, 10, tzinfo=UTC)  # type: ignore[attr-defined]
    assert fake.seen is not None and fake.seen.idempotency_key == "order-123456"
    assert fake.seen_auth == ["Bearer token-1"]


async def test_unavailable_seats_come_from_precondition_failure(env: tuple[FakeInventory, GrpcInventory]) -> None:
    fake, client = env
    fake.mode = "taken"
    with pytest.raises(SeatsUnavailableError) as exc:
        await hold(client)
    assert exc.value.seats == ["main-A-2"]


@pytest.mark.parametrize(
    ("mode", "error"),
    [("not_found", EventNotFoundError), ("reused", IdempotencyKeyReusedError), ("down", DependencyUnavailableError)],
)
async def test_error_codes(env: tuple[FakeInventory, GrpcInventory], mode: str, error: type[Exception]) -> None:
    fake, client = env
    fake.mode = mode
    with pytest.raises(error):
        await hold(client)


async def test_rejected_token_is_refreshed_once(env: tuple[FakeInventory, GrpcInventory]) -> None:
    fake, client = env
    fake.mode = "unauth_once"
    await hold(client)
    assert fake.seen_auth == ["Bearer token-1", "Bearer token-2"]


async def test_get_hold_maps_the_hold_for_an_order(env: tuple[FakeInventory, GrpcInventory]) -> None:
    fake, client = env
    hold = await client.get_hold(hold_id=uuid.UUID(HOLD), buyer_id="buyer-1")
    assert hold is not None
    assert (hold.hold_id, hold.event_id, hold.seat_ids) == (uuid.UUID(HOLD), EVENT, ["main-A-1", "main-A-2"])
    assert (hold.total_cents, hold.currency, hold.status) == (14500, "USD", inventory_pb2.HOLD_STATUS_HELD)
    assert hold.zones == (HeldZone("pista", 3, 1500),)
    assert hold.expires_at == datetime(2027, 1, 1, 12, 10, tzinfo=UTC)
    assert fake.seen_get.buyer_id == "buyer-1"
    fake.mode = "expired"
    lapsed = await client.get_hold(hold_id=uuid.UUID(HOLD), buyer_id="buyer-1")
    assert lapsed is not None and lapsed.status == inventory_pb2.HOLD_STATUS_EXPIRED


async def test_get_hold_of_someone_else_is_none(env: tuple[FakeInventory, GrpcInventory]) -> None:
    fake, client = env
    fake.mode = "not_found"
    assert await client.get_hold(hold_id=uuid.UUID(HOLD), buyer_id="buyer-2") is None
    fake.mode = "down"
    with pytest.raises(DependencyUnavailableError):
        await client.get_hold(hold_id=uuid.UUID(HOLD), buyer_id="buyer-1")
