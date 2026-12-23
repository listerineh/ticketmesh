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

From phase 15 slice c (C18) an order from a hold may carry a referral code:
promotions says what it gives (pricing.py has the rules) and reserves its
tickets against the code's cap. The order carries the total the buyer was
shown; another price is refused with price_changed. A total of 0 needs no
card: the hold is confirmed at once and the order is paid, with no payment.

From phase 17 (C27) an order from a hold may ask for the provider's payment page
(`checkout`) instead of carrying a token: payments opens it, and saga.py keeps
its link on the order for the buyer.

From phase 13 task b5a an order keeps a snapshot of its event (catalog.py),
read at placement alongside the referral code, so an event unpublished later
is still named on its orders. A catalog that does not answer never blocks a
sale: the order is placed without one.
"""

import asyncio
import hashlib
import uuid
from collections.abc import Callable
from dataclasses import dataclass
from datetime import UTC, datetime
from typing import Any

from opentelemetry import propagate
from sqlalchemy import func, select, tuple_, update
from sqlalchemy.dialects.postgresql import insert
from sqlalchemy.exc import IntegrityError
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker
from ticketmesh.inventory.v1 import inventory_pb2

from orders.catalog import Catalog, NoCatalog
from orders.errors import (
    AmountTooSmallError,
    DependencyUnavailableError,
    EventNotFoundError,
    HoldNotActiveError,
    HoldNotFoundError,
    IdempotencyKeyReusedError,
    OrderInProgressError,
    OrderNotFoundError,
    PaymentRequiredError,
    PriceChangedError,
    SeatsUnavailableError,
)
from orders.events import ORDER_PLACED_SUBJECT, Checkout, order_outcome, order_placed
from orders.inventory import HoldView, Inventory
from orders.models import Order, OrderStatus, OutboxMessage, RefundCause
from orders.pricing import Price, price, tickets_in
from orders.promotions import NoPromotions, Promotions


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
    # None only for a free order (total 0) or with a checkout; otherwise payment_required.
    payment_token: str | None = None
    # The code remembered for the hold's event; ignored when it does not apply.
    referral_code: str | None = None
    # The total the buyer was shown; None skips the check (older clients).
    expected_total_cents: int | None = None
    # The buyer pays on the provider's page (C27), never together with a token.
    checkout: Checkout | None = None

    def request_hash(self) -> str:
        # The first form is the one before slice c, so its replays still match.
        canonical = f"hold|{self.hold_id}|{self.payment_token or ''}"
        if self.referral_code is not None or self.expected_total_cents is not None:
            canonical += f"|{self.referral_code or ''}|{self.expected_total_cents}"
        if self.checkout is not None:
            canonical += f"|checkout|{self.checkout.return_url}|{self.checkout.locale}"
        return hashlib.sha256(canonical.encode()).hexdigest()


@dataclass(frozen=True)
class Placed:
    order: Order
    # False when an earlier request with the same key already produced it.
    created: bool


# The provider's floor for a charge, in cents (C27).
MIN_CHARGE_CENTS = 50

REJECTED_SEATS = "seats_unavailable"
REJECTED_NOT_ON_SALE = "event_not_on_sale"


@dataclass(frozen=True)
class EventRefunds:
    orders: int
    refunded: int
    in_progress: int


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
        promotions: Promotions | None = None,
        catalog: Catalog | None = None,
    ) -> None:
        self._sessions = sessions
        self._inventory = inventory
        self._clock = clock
        self._promotions: Promotions = promotions or NoPromotions()
        self._catalog: Catalog = catalog or NoCatalog()

    async def _event(self, event_id: uuid.UUID) -> dict[str, Any] | None:
        snap = await self._catalog.snapshot(event_id)
        return snap.as_json() if snap else None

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
        event = await self._event(req.event_id)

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
                    event=event,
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

    async def _held(self, hold_id: uuid.UUID, buyer_id: str) -> HoldView:
        hold = await self._inventory.get_hold(hold_id=hold_id, buyer_id=buyer_id)
        if hold is None:
            raise HoldNotFoundError(str(hold_id))
        if hold.status != inventory_pb2.HOLD_STATUS_HELD:
            raise HoldNotActiveError(expired=hold.status == inventory_pb2.HOLD_STATUS_EXPIRED)
        return hold

    async def quote(self, buyer_id: str, hold_id: uuid.UUID, referral_code: str | None) -> Price:
        """What an order from this hold would cost now (C18), reserving nothing."""
        hold = await self._held(hold_id, buyer_id)
        terms = None
        if referral_code:
            terms = await self._promotions.quote(code=referral_code, event_id=hold.event_id, tickets=tickets_in(hold))
        return price(hold, terms)

    async def place_from_hold(self, req: PlaceOrderFromHold) -> Placed:
        """An order from the buyer's own hold (C5): it takes the hold's seats
        and expiry, its price with the referral code (C18), and waits for the
        payment; it holds nothing itself. A free order is paid at once."""
        digest = req.request_hash()
        # A replay answers with its order whatever the hold has become since
        # (paid, lapsed), so it is looked up before the hold is read.
        existing = await self._by_key(req.buyer_id, req.idempotency_key)
        if existing is not None:
            order = _same_request(existing, digest)
            if order.status == OrderStatus.PENDING and order.from_hold:
                # A free order whose confirmation did not finish: finish it.
                return Placed(await self._settle_free(order.id), created=False)
            return Placed(order, created=False)

        hold = await self._held(req.hold_id, req.buyer_id)
        order_id = uuid.uuid4()
        redeem = (
            self._promotions.redeem(
                order_id=order_id, code=req.referral_code, event_id=hold.event_id, tickets=tickets_in(hold)
            )
            if req.referral_code
            else _none()
        )
        # Both answer within their deadlines and never raise: one wait, not two.
        terms, event = await asyncio.gather(redeem, self._event(hold.event_id))
        p = price(hold, terms)
        reserved = terms is not None and terms.discount is not None
        try:
            placed = await self._insert_from_hold(req, digest, hold, order_id, p, event)
        except BaseException:
            if reserved:
                await self._promotions.release(order_id=order_id)
            raise
        if placed.order.id != order_id and reserved:
            await self._promotions.release(order_id=order_id)  # the same key raced us and won
        if placed.created and placed.order.status == OrderStatus.PENDING:
            return Placed(await self._settle_free(order_id), created=True)
        return placed

    async def _insert_from_hold(
        self,
        req: PlaceOrderFromHold,
        digest: str,
        hold: HoldView,
        order_id: uuid.UUID,
        p: Price,
        event: dict[str, Any] | None,
    ) -> Placed:
        if req.expected_total_cents is not None and req.expected_total_cents != p.total_cents:
            raise PriceChangedError(p)
        free = p.total_cents == 0
        if not free and not req.payment_token and req.checkout is None:
            raise PaymentRequiredError("an order with a total above 0 needs a checkout or a paymentToken")
        if not free and req.checkout is not None and p.total_cents < MIN_CHARGE_CENTS:
            raise AmountTooSmallError(f"{p.total_cents} cents is less than the provider charges")
        try:
            async with self._sessions.begin() as s:
                inserted = (
                    await s.execute(
                        insert(Order)
                        .values(
                            id=order_id,
                            buyer_id=req.buyer_id,
                            idempotency_key=req.idempotency_key,
                            request_hash=digest,
                            event_id=hold.event_id,
                            seat_ids=hold.seat_ids,
                            # A free order is confirmed next (_settle_free); a
                            # crash in between is finished by the replay.
                            status=OrderStatus.PENDING if free else OrderStatus.AWAITING_PAYMENT,
                            hold_id=hold.hold_id,
                            total_cents=p.total_cents,
                            subtotal_cents=p.subtotal_cents,
                            discount_cents=p.discount_cents,
                            referral_code=p.referral.code if p.referral else None,
                            referral_label=p.referral.label if p.referral else None,
                            currency=hold.currency,
                            hold_expires_at=hold.expires_at,
                            payment_token=req.payment_token,
                            from_hold=True,
                            zones=[z.as_json() for z in hold.zones],
                            event=event,
                        )
                        .on_conflict_do_nothing(constraint="orders_buyer_idempotency_key")
                        .returning(Order)
                    )
                ).scalar_one_or_none()
                if inserted is not None:
                    if not free:
                        envelope = order_placed(inserted, self._clock(), checkout=req.checkout)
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
                paying = await self._paying(req.hold_id, req.buyer_id)
                if paying is None:  # it ended just now: the same request may place its order
                    raise DependencyUnavailableError("the order paying this hold has just ended") from exc
                raise OrderInProgressError(str(req.hold_id), paying) from exc
            raise
        # The same key raced us and won: answer with its order.
        winner = await self._by_key(req.buyer_id, req.idempotency_key)
        assert winner is not None
        return Placed(_same_request(winner, digest), created=False)

    async def _paying(self, hold_id: uuid.UUID, buyer_id: str) -> uuid.UUID | None:
        """The order already paying this hold; None if it ended in the meantime."""
        open_order = select(Order.id).where(
            Order.hold_id == hold_id,
            Order.buyer_id == buyer_id,
            Order.status.in_([OrderStatus.PENDING, OrderStatus.AWAITING_PAYMENT]),
        )
        async with self._sessions() as s:
            return (await s.execute(open_order.limit(1))).scalar_one_or_none()

    async def _settle_free(self, order_id: uuid.UUID) -> Order:
        """A free order skips payments (decision 6): inventory sells the seats
        now, and the order is paid, with no payment id. If the hold lapsed in
        between, the order expires, which gives the code's tickets back."""
        async with self._sessions.begin() as s:
            order = await s.get(Order, order_id, with_for_update=True)
            assert order is not None and order.hold_id is not None
            if order.status != OrderStatus.PENDING:
                return order  # a concurrent replay finished it
            if await self._inventory.confirm_hold(hold_id=order.hold_id, buyer_id=order.buyer_id):
                order.status = OrderStatus.PAID
            else:
                order.status = OrderStatus.EXPIRED
            subject, envelope = order_outcome(order, self._clock())
            s.add(
                OutboxMessage(
                    id=uuid.UUID(envelope["id"]), subject=subject, payload=envelope, traceparent=_traceparent()
                )
            )
            await s.flush()
            await s.refresh(order)
            return order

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

    async def event_refunds(self, event_id: uuid.UUID) -> EventRefunds:
        """An event's paid orders and how many its cancel has refunded (C23). An
        event orders never saw is all zeros: only catalog knows it exists."""
        by_cancel = Order.refund_cause == RefundCause.EVENT_CANCELLED
        q = select(
            func.count().filter(Order.status == OrderStatus.PAID),
            func.count().filter(Order.status == OrderStatus.REFUNDED, by_cancel),
            func.count().filter(Order.status == OrderStatus.REFUNDING, by_cancel),
        ).where(
            Order.event_id == event_id,
            Order.status.in_([OrderStatus.PAID, OrderStatus.REFUNDING, OrderStatus.REFUNDED]),
        )
        async with self._sessions() as s:
            paid, refunded, in_progress = (await s.execute(q)).one()
        return EventRefunds(paid + refunded + in_progress, refunded, in_progress)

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


async def _none() -> None:
    return None


def _same_request(order: Order, digest: str) -> Order:
    if order.request_hash != digest:
        raise IdempotencyKeyReusedError("this Idempotency-Key was used for a different order")
    return order
