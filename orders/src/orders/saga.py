"""The payment saga: what an order becomes once payments reports, and what
happens to orders nobody pays for.

    awaiting_payment --succeeded, seats confirmed--> paid
    awaiting_payment --succeeded, hold lapsed-----> refunding --refunded--> refunded
    awaiting_payment --failed, hold released------> cancelled
    awaiting_payment --sweeper, hold released-----> expired --succeeded (late)--> refunding

Each payment event is handled in ONE transaction that holds the order row
lock (SELECT ... FOR UPDATE) while it calls inventory, bounded by the gRPC
deadline. The inbox row, the status change and any outbox event commit
together, or nothing does. The expiry sweeper takes rows with SKIP LOCKED,
so it never races a payment that is being applied.

Inventory is the source of truth for the seats: an order is paid only if
ConfirmHold says the seats are ours.
"""

import asyncio
import json
import uuid
from collections.abc import Callable
from dataclasses import dataclass
from datetime import UTC, datetime, timedelta
from enum import StrEnum

import structlog
from opentelemetry import propagate
from pydantic import ValidationError
from sqlalchemy import select
from sqlalchemy.dialects.postgresql import insert
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from orders.events import (
    PAYMENT_FAILED_SUBJECT,
    PAYMENT_REFUNDED_SUBJECT,
    PAYMENT_SUCCEEDED_SUBJECT,
    REFUND_REQUESTED_SUBJECT,
    PaymentData,
    PaymentFailed,
    PaymentRefunded,
    PaymentSucceeded,
    order_outcome,
    refund_requested,
)
from orders.inventory import HoldSettlement
from orders.models import InboxMessage, Order, OrderStatus, OutboxMessage

log = structlog.get_logger("orders.saga")


class Outcome(StrEnum):
    ACK = "ack"
    RETRY = "retry"  # transient: redeliver later
    POISON = "poison"  # will never succeed: dead-letter it


@dataclass(frozen=True)
class Result:
    outcome: Outcome
    message_id: str
    duplicate: bool = False
    err: Exception | None = None


class PoisonMessageError(Exception):
    pass


def _peek_id(data: bytes) -> str:
    try:
        return str(json.loads(data).get("id", ""))
    except Exception:
        return ""


def _traceparent() -> str | None:
    carrier: dict[str, str] = {}
    propagate.inject(carrier)
    return carrier.get("traceparent")


# Final states the buyer hears about (orders.order.<status>, for notifier).
# REFUNDING is not one of them: REFUNDED follows.
FINAL_STATUSES = {OrderStatus.PAID, OrderStatus.CANCELLED, OrderStatus.EXPIRED, OrderStatus.REFUNDED}


def _emit_outcome(s: AsyncSession, order: Order, now: datetime) -> None:
    subject, envelope = order_outcome(order, now)
    s.add(OutboxMessage(id=uuid.UUID(envelope["id"]), subject=subject, payload=envelope, traceparent=_traceparent()))


class PaymentSaga:
    def __init__(
        self,
        sessions: async_sessionmaker[AsyncSession],
        inventory: HoldSettlement,
        *,
        clock: Callable[[], datetime] = lambda: datetime.now(UTC),
    ) -> None:
        self._sessions = sessions
        self._inventory = inventory
        self._clock = clock

    async def process(self, subject: str, data: bytes, *, attempt: int = 1) -> Result:
        try:
            if subject == PAYMENT_SUCCEEDED_SUBJECT:
                ev: PaymentSucceeded | PaymentFailed | PaymentRefunded = PaymentSucceeded.model_validate_json(data)
            elif subject == PAYMENT_FAILED_SUBJECT:
                ev = PaymentFailed.model_validate_json(data)
            elif subject == PAYMENT_REFUNDED_SUBJECT:
                ev = PaymentRefunded.model_validate_json(data)
            else:
                raise PoisonMessageError(f"unexpected subject {subject}")
            return await self._apply(subject, ev)
        except (ValidationError, PoisonMessageError) as e:
            return Result(Outcome.POISON, _peek_id(data), err=e)
        except Exception as e:
            # Inventory or database trouble: the transaction rolled back
            # (inbox row included), so a redelivery starts from scratch.
            return Result(Outcome.RETRY, _peek_id(data), err=e)

    async def _apply(self, subject: str, ev: PaymentSucceeded | PaymentFailed | PaymentRefunded) -> Result:
        msg_id, d = str(ev.id), ev.data
        async with self._sessions.begin() as s:
            recorded = await s.execute(
                insert(InboxMessage)
                .values(message_id=ev.id, subject=subject)
                .on_conflict_do_nothing()
                .returning(InboxMessage.message_id)
            )
            if recorded.first() is None:
                return Result(Outcome.ACK, msg_id, duplicate=True)
            order = await s.get(Order, d.order_id, with_for_update=True)
            if order is None:
                raise PoisonMessageError(f"no order {d.order_id}")
            if (order.total_cents, order.currency) != (d.amount_cents, d.currency):
                raise PoisonMessageError("payment amount does not match the order")

            if isinstance(ev, PaymentSucceeded):
                changed = await self._succeeded(s, order, d)
            elif isinstance(ev, PaymentFailed):
                changed = await self._failed(order, ev.data.reason)
            else:
                changed = self._refunded(order)
            if changed and order.status in FINAL_STATUSES:
                _emit_outcome(s, order, self._clock())
            if changed:
                log.info("order settled", order_id=str(order.id), status=order.status, payment_id=str(d.payment_id))
        return Result(Outcome.ACK, msg_id, duplicate=not changed)

    async def _succeeded(self, s: AsyncSession, order: Order, d: PaymentData) -> bool:
        match order.status:
            case OrderStatus.AWAITING_PAYMENT:
                assert order.hold_id
                order.payment_id = d.payment_id
                if await self._inventory.confirm_hold(hold_id=order.hold_id, buyer_id=order.buyer_id):
                    order.status = OrderStatus.PAID
                else:
                    self._request_refund(s, order, d.payment_id)  # the hold lapsed: the seats are gone
                return True
            case OrderStatus.EXPIRED:
                order.payment_id = d.payment_id
                self._request_refund(s, order, d.payment_id)  # paid too late
                return True
            case OrderStatus.PAID | OrderStatus.REFUNDING | OrderStatus.REFUNDED if order.payment_id == d.payment_id:
                return False  # another event for a payment we already applied
            case _:
                raise PoisonMessageError(f"payment succeeded for a {order.status} order")

    async def _failed(self, order: Order, reason: str) -> bool:
        match order.status:
            case OrderStatus.AWAITING_PAYMENT:
                assert order.hold_id
                # An order from the buyer's own hold leaves it to them: they may
                # try another card before it lapses (C5). Otherwise the seats
                # the order held go back now.
                if not order.from_hold:
                    await self._inventory.release_hold(hold_id=order.hold_id, buyer_id=order.buyer_id)
                order.status = OrderStatus.CANCELLED
                order.cancellation_reason = reason
                return True
            case OrderStatus.CANCELLED | OrderStatus.EXPIRED:
                return False  # nothing to undo: the seats are already back
            case _:
                raise PoisonMessageError(f"payment failed for a {order.status} order")

    def _refunded(self, order: Order) -> bool:
        match order.status:
            case OrderStatus.REFUNDING:
                order.status = OrderStatus.REFUNDED
                return True
            case OrderStatus.REFUNDED:
                return False
            case _:
                raise PoisonMessageError(f"refund reported for a {order.status} order")

    def _request_refund(self, s: AsyncSession, order: Order, payment_id: uuid.UUID) -> None:
        order.status = OrderStatus.REFUNDING
        envelope = refund_requested(order, payment_id, self._clock())
        s.add(
            OutboxMessage(
                id=uuid.UUID(envelope["id"]),
                subject=REFUND_REQUESTED_SUBJECT,
                payload=envelope,
                traceparent=_traceparent(),
            )
        )


class ExpirySweeper:
    """Expires orders whose hold lapsed without a payment report, and gives
    their seats back. One order per transaction, taken with SKIP LOCKED: a
    payment being applied holds that row's lock, so the sweeper skips it.

    Releasing is a courtesy: inventory's own sweeper frees lapsed holds
    anyway. What matters is that the order stops waiting."""

    def __init__(
        self,
        sessions: async_sessionmaker[AsyncSession],
        inventory: HoldSettlement,
        *,
        interval_s: float = 5,
        grace_s: float = 5,
        batch_size: int = 50,
        clock: Callable[[], datetime] = lambda: datetime.now(UTC),
    ) -> None:
        self._sessions = sessions
        self._inventory = inventory
        self._interval = interval_s
        self._grace = timedelta(seconds=grace_s)
        self._batch = batch_size
        self._clock = clock
        self._stopping = asyncio.Event()
        self.running = False

    async def run_once(self) -> int:
        expired = 0
        while expired < self._batch:
            async with self._sessions.begin() as s:
                order = (
                    await s.execute(
                        select(Order)
                        .where(
                            Order.status == OrderStatus.AWAITING_PAYMENT,
                            Order.hold_expires_at < self._clock() - self._grace,
                        )
                        .order_by(Order.hold_expires_at)
                        .limit(1)
                        .with_for_update(skip_locked=True)
                    )
                ).scalar_one_or_none()
                if order is None:
                    return expired
                assert order.hold_id
                await self._inventory.release_hold(hold_id=order.hold_id, buyer_id=order.buyer_id)
                order.status = OrderStatus.EXPIRED
                _emit_outcome(s, order, self._clock())
            log.info("order expired", order_id=str(order.id))
            expired += 1
        return expired

    async def run(self) -> None:
        self.running = True
        backoff = 0.0
        try:
            while not self._stopping.is_set():
                try:
                    n = await self.run_once()
                    backoff = 0.0
                    if n < self._batch:
                        await self._sleep(self._interval)
                except Exception:
                    # That order's transaction rolled back: it is retried next pass.
                    backoff = min(backoff * 2 or 0.5, 10.0)
                    log.exception("expiry sweep failed", backoff_s=backoff)
                    await self._sleep(backoff)
        finally:
            self.running = False

    async def _sleep(self, seconds: float) -> None:
        try:
            await asyncio.wait_for(self._stopping.wait(), timeout=seconds)
        except TimeoutError:
            pass

    def stop(self) -> None:
        self._stopping.set()
