"""Inventory gRPC client: the orders side of
contracts/proto/ticketmesh/inventory/v1/inventory.proto."""

import uuid
from dataclasses import dataclass
from datetime import UTC, datetime
from typing import Any, Protocol

import grpc
from google.rpc import error_details_pb2, status_pb2
from ticketmesh.inventory.v1 import inventory_pb2, inventory_pb2_grpc

from orders import deadline
from orders.errors import (
    DependencyUnavailableError,
    EventNotFoundError,
    IdempotencyKeyReusedError,
    SeatsUnavailableError,
)
from orders.tokens import ServiceTokenProvider


def open_channel(target: str, *, tls: bool) -> grpc.aio.Channel:
    """Plaintext h2c to the sidecar locally; TLS on Cloud Run, where
    inventory is reached at <service>.run.app:443 (ADR 0009)."""
    if tls:
        return grpc.aio.secure_channel(target, grpc.ssl_channel_credentials())
    return grpc.aio.insecure_channel(target)


@dataclass(frozen=True)
class HeldSeats:
    hold_id: uuid.UUID
    seat_ids: list[str]
    total_cents: int
    currency: str
    expires_at: datetime
    replayed: bool


@dataclass(frozen=True)
class HeldZone:
    zone_id: str
    quantity: int
    price_cents: int

    def as_json(self) -> dict[str, Any]:
        return {"zoneId": self.zone_id, "quantity": self.quantity, "priceCents": self.price_cents}


@dataclass(frozen=True)
class HoldView:
    """A hold as inventory reads it now (GetHold): what an order from it takes."""

    hold_id: uuid.UUID
    event_id: uuid.UUID
    seat_ids: list[str]
    total_cents: int
    currency: str
    expires_at: datetime
    # inventory_pb2.HOLD_STATUS_*; a hold past its expiry already reads EXPIRED.
    status: int
    # Places in standing zones (slice d); none for a hold of seats only.
    zones: tuple[HeldZone, ...] = ()
    # Each seat's price, in seat_ids order: what a fixed discount comes off (C18).
    seat_prices: tuple[int, ...] = ()


class Inventory(Protocol):
    async def hold_seats(
        self, *, event_id: uuid.UUID, buyer_id: str, seat_ids: list[str], idempotency_key: str
    ) -> HeldSeats: ...

    async def get_hold(self, *, hold_id: uuid.UUID, buyer_id: str) -> HoldView | None: ...

    # A free order confirms its hold at once, with no payment (C18).
    async def confirm_hold(self, *, hold_id: uuid.UUID, buyer_id: str) -> bool: ...


class HoldSettlement(Protocol):
    """What the payment saga needs from inventory."""

    async def confirm_hold(self, *, hold_id: uuid.UUID, buyer_id: str) -> bool: ...

    async def release_hold(self, *, hold_id: uuid.UUID, buyer_id: str) -> None: ...


# Codes that mean "try again later" rather than "this request is wrong".
_TRANSIENT = {
    grpc.StatusCode.UNAVAILABLE,
    grpc.StatusCode.DEADLINE_EXCEEDED,
    grpc.StatusCode.RESOURCE_EXHAUSTED,
    grpc.StatusCode.ABORTED,
}


def unavailable_seats(err: grpc.aio.AioRpcError) -> list[str]:
    """Reads the PreconditionFailure the server attaches to FAILED_PRECONDITION
    (google.rpc error model, carried in the grpc-status-details-bin trailer)."""
    for key, value in err.trailing_metadata() or ():
        if key == "grpc-status-details-bin" and isinstance(value, bytes):
            status = status_pb2.Status.FromString(value)
            seats: list[str] = []
            for detail in status.details:
                if detail.Is(error_details_pb2.PreconditionFailure.DESCRIPTOR):
                    pf = error_details_pb2.PreconditionFailure()
                    detail.Unpack(pf)
                    seats += [v.subject for v in pf.violations if v.type == "SEAT_UNAVAILABLE"]
            return seats
    return []


class GrpcInventory:
    def __init__(self, channel: grpc.aio.Channel, tokens: ServiceTokenProvider, deadline_s: float) -> None:
        self._stub = inventory_pb2_grpc.InventoryServiceStub(channel)  # type: ignore[no-untyped-call]  # generated code
        self._tokens = tokens
        self._deadline = deadline_s

    async def hold_seats(
        self, *, event_id: uuid.UUID, buyer_id: str, seat_ids: list[str], idempotency_key: str
    ) -> HeldSeats:
        request = inventory_pb2.HoldSeatsRequest(
            event_id=str(event_id), buyer_id=buyer_id, seat_ids=seat_ids, idempotency_key=idempotency_key
        )
        try:
            resp: inventory_pb2.HoldSeatsResponse = await self._rpc("HoldSeats", request)
        except grpc.aio.AioRpcError as err:
            code = err.code()
            if code == grpc.StatusCode.FAILED_PRECONDITION:
                raise SeatsUnavailableError(unavailable_seats(err) or seat_ids) from err
            if code == grpc.StatusCode.NOT_FOUND:
                raise EventNotFoundError(err.details() or "event not found") from err
            if code == grpc.StatusCode.ALREADY_EXISTS:
                raise IdempotencyKeyReusedError(err.details() or "idempotency key reused") from err
            raise _unexpected("HoldSeats", err) from err
        hold = resp.hold
        return HeldSeats(
            hold_id=uuid.UUID(hold.hold_id),
            seat_ids=[s.seat_id for s in hold.seats],
            total_cents=hold.total_cents,
            currency=hold.currency,
            expires_at=hold.expires_at.ToDatetime(tzinfo=UTC),
            replayed=resp.replayed,
        )

    async def confirm_hold(self, *, hold_id: uuid.UUID, buyer_id: str) -> bool:
        """Sells the hold's seats. True if they are ours (now or from an
        earlier attempt), False if the hold lapsed and the seats are gone.

        ConfirmHold itself is not idempotent: a second call on a confirmed
        hold fails with FAILED_PRECONDITION, exactly like a lapsed one. So on
        that error we ask GetHold which of the two it was."""
        try:
            await self._rpc("ConfirmHold", inventory_pb2.ConfirmHoldRequest(hold_id=str(hold_id)))
            return True
        except grpc.aio.AioRpcError as err:
            if err.code() != grpc.StatusCode.FAILED_PRECONDITION:
                raise _unexpected("ConfirmHold", err) from err
        return await self.hold_status(hold_id=hold_id, buyer_id=buyer_id) == inventory_pb2.HOLD_STATUS_CONFIRMED

    async def release_hold(self, *, hold_id: uuid.UUID, buyer_id: str) -> None:
        """Gives the seats back. A hold that is no longer active (lapsed,
        released before) has nothing to give back: that is success too."""
        try:
            await self._rpc("ReleaseHold", inventory_pb2.ReleaseHoldRequest(hold_id=str(hold_id), buyer_id=buyer_id))
        except grpc.aio.AioRpcError as err:
            if err.code() != grpc.StatusCode.FAILED_PRECONDITION:
                raise _unexpected("ReleaseHold", err) from err

    async def get_hold(self, *, hold_id: uuid.UUID, buyer_id: str) -> HoldView | None:
        """The buyer's hold, or None when it is unknown or someone else's."""
        try:
            resp: inventory_pb2.GetHoldResponse = await self._rpc(
                "GetHold", inventory_pb2.GetHoldRequest(hold_id=str(hold_id), buyer_id=buyer_id)
            )
        except grpc.aio.AioRpcError as err:
            if err.code() == grpc.StatusCode.NOT_FOUND:
                return None
            raise _unexpected("GetHold", err) from err
        hold = resp.hold
        return HoldView(
            hold_id=uuid.UUID(hold.hold_id),
            event_id=uuid.UUID(hold.event_id),
            seat_ids=[s.seat_id for s in hold.seats],
            total_cents=hold.total_cents,
            currency=hold.currency,
            expires_at=hold.expires_at.ToDatetime(tzinfo=UTC),
            status=int(hold.status),
            zones=tuple(HeldZone(z.zone_id, z.quantity, z.price_cents) for z in hold.zones),
            seat_prices=tuple(s.price_cents for s in hold.seats),
        )

    async def hold_status(self, *, hold_id: uuid.UUID, buyer_id: str) -> int:
        try:
            resp: inventory_pb2.GetHoldResponse = await self._rpc(
                "GetHold", inventory_pb2.GetHoldRequest(hold_id=str(hold_id), buyer_id=buyer_id)
            )
        except grpc.aio.AioRpcError as err:
            raise _unexpected("GetHold", err) from err
        return int(resp.hold.status)

    async def _rpc(self, method: str, request: Any, *, retry_auth: bool = True) -> Any:
        """One authenticated call. Transient codes become
        DependencyUnavailableError; any other error is re-raised for the
        caller to interpret."""
        # The gateway's deadline caps ours: no point waiting past the client.
        timeout = deadline.budget(self._deadline)
        if timeout <= 0:
            raise DependencyUnavailableError(f"inventory {method}: request deadline already passed")
        token = await self._tokens.get()
        try:
            return await getattr(self._stub, method)(
                request, timeout=timeout, metadata=(("authorization", f"Bearer {token}"),)
            )
        except grpc.aio.AioRpcError as err:
            code = err.code()
            if code == grpc.StatusCode.UNAUTHENTICATED and retry_auth:
                # A cached token can be rejected after a key rotation: fetch a
                # fresh one and try exactly once more.
                self._tokens.invalidate()
                return await self._rpc(method, request, retry_auth=False)
            if code in _TRANSIENT:
                raise DependencyUnavailableError(f"inventory {method}: {code.name}") from err
            raise


def _unexpected(method: str, err: grpc.aio.AioRpcError) -> RuntimeError:
    # A freshly issued token rejected again, PERMISSION_DENIED,
    # INVALID_ARGUMENT, NOT_FOUND for our own hold, INTERNAL: misconfiguration
    # or bugs. Fail loudly instead of pretending a retry might help.
    return RuntimeError(f"inventory {method} failed: {err.code().name}: {err.details()}")
