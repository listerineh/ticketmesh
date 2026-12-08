"""Order placement: idempotent end to end, across a database and a gRPC call
that cannot share one transaction.

    tx1   claim the (buyer, Idempotency-Key) row: INSERT ... ON CONFLICT DO NOTHING
    gRPC  HoldSeats with idempotency_key = "order-<order id>"
    tx2   UPDATE ... WHERE status = 'pending', plus the outbox row

Every step is safe to repeat. If the process dies after the gRPC call, the
order stays "pending"; the client's retry with the same key finds it, calls
HoldSeats again with the same derived key, and inventory returns the SAME
hold. No seats are taken twice and no order is created twice.

An order can also be placed from the buyer's own hold (C5): the buyer held
seats with a countdown and now pays. Then there is no gRPC side effect to
recover: the hold is read (GetHold), and one transaction inserts the order
already awaiting payment, with its outbox row. One open order per hold is a
unique index, so twenty cards tapped at once make one order.
"""

import hashlib
import uuid
from collections.abc import Callable
from dataclasses import dataclass
from datetime import UTC, datetime

from opentelemetry import propagate
from sqlalchemy import select, tuple_, update
from sqlalchemy.dialects.postgresql import insert
from sqlalchemy.exc import IntegrityError
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker
from ticketmesh.inventory.v1 import inventory_pb2

from orders.errors import (
    EventNotFoundError,
    HoldNotActiveError,
    HoldNotFoundError,
    IdempotencyKeyReusedError,
    OrderInProgressError,
    OrderNotFoundError,
    SeatsUnavailableError,
)
from orders.events import ORDER_PLACED_SUBJECT, order_placed
from orders.inventory import Inventory
from orders.models import Order, OrderStatus, OutboxMessage


@dataclass(frozen=True)
class PlaceOrder:
    buyer_id: str
    idempotency_key: str
    event_id: uuid.UUID
    seat_ids: list[str]
    payment_token: str | None = None

    def request_hash(self) -> str:
        # The token is part of the request: the same key with another payment
        # method is a different order attempt.
        canonical = f"{self.event_id}|{','.join(sorted(self.seat_ids))}|{self.payment_token or ''}"
        return hashlib.sha256(canonical.encode()).hexdigest()


@dataclass(frozen=True)
class PlaceOrderFromHold:
    buyer_id: str
    idempotency_key: str
    hold_id: uuid.UUID
    payment_token: str

    def request_hash(self) -> str:
        return hashlib.sha256(f"hold|{self.hold_id}|{self.payment_token}".encode()).hexdigest()


@dataclass(frozen=True)
class Placed:
    order: Order
    # False when an earlier request with the same key already produced it.
    created: bool


REJECTED_SEATS = "seats_unavailable"
REJECTED_NOT_ON_SALE = "event_not_on_sale"


@dataclass(frozen=True)
class OrderPage:
    items: list[Order]
    # (createdAt, id) of the last item when more orders follow, else None.
    after: tuple[datetime, uuid.UUID] | None


def hold_key(order_id: uuid.UUID) -> str:
    """The inventory idempotency key is derived from the order, so every retry
    of this order asks inventory for the same hold."""
    return f"order-{order_id}"


def _traceparent() -> str | None:
    carrier: dict[str, str] = {}
    propagate.inject(carrier)
    return carrier.get("traceparent")


class OrderService:
    def __init__(
        self,
        sessions: async_sessionmaker[AsyncSession],
        inventory: Inventory,
        clock: Callable[[], datetime] = lambda: datetime.now(UTC),
    ) -> None:
        self._sessions = sessions
        self._inventory = inventory
        self._clock = clock

    async def place(self, req: PlaceOrder) -> Placed:
        order, inserted = await self._claim(req)
        if order.status != OrderStatus.PENDING:
            return Placed(order, created=False)

        try:
            held = await self._inventory.hold_seats(
                event_id=req.event_id, buyer_id=req.buyer_id, seat_ids=req.seat_ids, idempotency_key=hold_key(order.id)
            )
        except SeatsUnavailableError as exc:
            # A business outcome, not a failure: the order is rejected, and a
            # retry with the same key returns this same rejected order.
            return Placed(await self._reject(order.id, REJECTED_SEATS, exc.seats), created=inserted)
        except EventNotFoundError:
            return Placed(await self._reject(order.id, REJECTED_NOT_ON_SALE, None), created=inserted)
        # DependencyUnavailableError and anything else propagate: the order
        # stays pending and a retry with the same key resumes from here.

        async with self._sessions.begin() as s:
            result = await s.execute(
                update(Order)
                .where(Order.id == order.id, Order.status == OrderStatus.PENDING)
                .values(
                    status=OrderStatus.AWAITING_PAYMENT,
                    hold_id=held.hold_id,
                    total_cents=held.total_cents,
                    currency=held.currency,
                    hold_expires_at=held.expires_at,
                )
                .returning(Order)
            )
            updated = result.scalar_one_or_none()
            if updated is not None:
                # Only the request that moved the order out of pending emits
                # the event, in the same transaction as the state change.
                envelope = order_placed(updated, self._clock())
                s.add(
                    OutboxMessage(
                        id=uuid.UUID(envelope["id"]),
                        subject=ORDER_PLACED_SUBJECT,
                        payload=envelope,
                        traceparent=_traceparent(),
                    )
                )
                return Placed(updated, created=inserted)
        # A concurrent request (a retry with the same key) finished the order
        # first: return its result. "created" still means "this request
        # inserted the order", so exactly one response is a 201 whoever wins.
        return Placed(await self._get(order.id), created=inserted)

    async def place_from_hold(self, req: PlaceOrderFromHold) -> Placed:
        """An order from the buyer's own hold (C5): it takes the hold's seats,
        total and expiry and waits for the payment; it holds nothing itself."""
        digest = req.request_hash()
        # A replay answers with its order whatever the hold has become since
        # (paid, lapsed), so it is looked up before the hold is read.
        existing = await self._by_key(req.buyer_id, req.idempotency_key)
        if existing is not None:
            return Placed(_same_request(existing, digest), created=False)

        hold = await self._inventory.get_hold(hold_id=req.hold_id, buyer_id=req.buyer_id)
        if hold is None:
            raise HoldNotFoundError(str(req.hold_id))
        if hold.status != inventory_pb2.HOLD_STATUS_HELD:
            raise HoldNotActiveError(expired=hold.status == inventory_pb2.HOLD_STATUS_EXPIRED)

        try:
            async with self._sessions.begin() as s:
                inserted = (
                    await s.execute(
                        insert(Order)
                        .values(
                            id=uuid.uuid4(),
                            buyer_id=req.buyer_id,
                            idempotency_key=req.idempotency_key,
                            request_hash=digest,
                            event_id=hold.event_id,
                            seat_ids=hold.seat_ids,
                            status=OrderStatus.AWAITING_PAYMENT,
                            hold_id=hold.hold_id,
                            total_cents=hold.total_cents,
                            currency=hold.currency,
                            hold_expires_at=hold.expires_at,
                            payment_token=req.payment_token,
                            from_hold=True,
                            zones=[z.as_json() for z in hold.zones],
                        )
                        .on_conflict_do_nothing(constraint="orders_buyer_idempotency_key")
                        .returning(Order)
                    )
                ).scalar_one_or_none()
                if inserted is not None:
                    envelope = order_placed(inserted, self._clock())
                    s.add(
                        OutboxMessage(
                            id=uuid.UUID(envelope["id"]),
                            subject=ORDER_PLACED_SUBJECT,
                            payload=envelope,
                            traceparent=_traceparent(),
                        )
                    )
                    return Placed(inserted, created=True)
        except IntegrityError as exc:
            if "orders_one_open_order_per_hold" in str(exc.orig):
                raise OrderInProgressError(str(req.hold_id)) from exc
            raise
        # The same key raced us and won: answer with its order.
        winner = await self._by_key(req.buyer_id, req.idempotency_key)
        assert winner is not None
        return Placed(_same_request(winner, digest), created=False)

    async def _by_key(self, buyer_id: str, key: str) -> Order | None:
        async with self._sessions() as s:
            return (
                await s.execute(select(Order).where(Order.buyer_id == buyer_id, Order.idempotency_key == key))
            ).scalar_one_or_none()

    async def _claim(self, req: PlaceOrder) -> tuple[Order, bool]:
        """Returns the order for (buyer, key), creating it if needed."""
        digest = req.request_hash()
        async with self._sessions.begin() as s:
            new_id = uuid.uuid4()
            # A concurrent claim with the same key blocks on the unique index
            # until ours commits, then does nothing and reads our row.
            inserted = await s.execute(
                insert(Order)
                .values(
                    id=new_id,
                    buyer_id=req.buyer_id,
                    idempotency_key=req.idempotency_key,
                    request_hash=digest,
                    event_id=req.event_id,
                    seat_ids=req.seat_ids,
                    status=OrderStatus.PENDING,
                    payment_token=req.payment_token,
                )
                .on_conflict_do_nothing(constraint="orders_buyer_idempotency_key")
                .returning(Order.id)
            )
            was_inserted = inserted.scalar_one_or_none() is not None
            order = (
                await s.execute(
                    select(Order).where(Order.buyer_id == req.buyer_id, Order.idempotency_key == req.idempotency_key)
                )
            ).scalar_one()
        if order.request_hash != digest:
            raise IdempotencyKeyReusedError("this Idempotency-Key was used for a different order")
        return order, was_inserted

    async def _reject(self, order_id: uuid.UUID, reason: str, seats: list[str] | None) -> Order:
        async with self._sessions.begin() as s:
            await s.execute(
                update(Order)
                .where(Order.id == order_id, Order.status == OrderStatus.PENDING)
                .values(status=OrderStatus.REJECTED, rejection_reason=reason, unavailable_seats=seats)
            )
        return await self._get(order_id)

    async def _get(self, order_id: uuid.UUID) -> Order:
        async with self._sessions() as s:
            order = await s.get(Order, order_id)
            if order is None:
                raise OrderNotFoundError(str(order_id))
            return order

    async def get_for_buyer(self, order_id: uuid.UUID, buyer_id: str) -> Order:
        """Someone else's order is reported as not found, so ids cannot be probed."""
        async with self._sessions() as s:
            order = (
                await s.execute(select(Order).where(Order.id == order_id, Order.buyer_id == buyer_id))
            ).scalar_one_or_none()
        if order is None:
            raise OrderNotFoundError(str(order_id))
        return order

    async def list_for_buyer(
        self, buyer_id: str, limit: int, after: tuple[datetime, uuid.UUID] | None = None
    ) -> OrderPage:
        """The buyer's orders, newest first, by keyset on (created_at, id) so an
        order placed between two pages shifts nothing: it is newer than the
        cursor and shows only on a fresh first page. Served by the index
        orders_buyer_newest (0006). Reads one more row to know a next page exists."""
        q = select(Order).where(Order.buyer_id == buyer_id)
        if after is not None:
            q = q.where(tuple_(Order.created_at, Order.id) < tuple_(*after))
        q = q.order_by(Order.created_at.desc(), Order.id.desc()).limit(limit + 1)
        async with self._sessions() as s:
            rows = list((await s.execute(q)).scalars())
        items = rows[:limit]
        more = len(rows) > limit
        return OrderPage(items, (items[-1].created_at, items[-1].id) if more else None)


def _same_request(order: Order, digest: str) -> Order:
    if order.request_hash != digest:
        raise IdempotencyKeyReusedError("this Idempotency-Key was used for a different order")
    return order
