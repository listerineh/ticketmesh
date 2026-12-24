"""The payment saga: what an order becomes once payments reports, and what
happens to orders nobody pays for.

    awaiting_payment --action required------------> awaiting_payment, with the payment page (C27)
    awaiting_payment --succeeded, seats confirmed--> paid
    awaiting_payment --succeeded, hold lapsed-----> refunding --refunded--> refunded
    awaiting_payment --failed, hold released------> cancelled
    awaiting_payment --sweeper, hold released-----> expired --succeeded (late)--> refunding
    awaiting_payment --event cancelled------------> expired (refunds.py)
    paid             --event cancelled------------> refunding (refunds.py, C23)

Each payment event is handled in ONE transaction that holds the order row
lock (SELECT ... FOR UPDATE) while it calls inventory, bounded by the gRPC
deadline. The inbox row, the status change and any outbox event commit
together, or nothing does. The expiry sweeper takes rows with SKIP LOCKED,
so it never races a payment that is being applied.

Inventory is the source of truth for the seats: an order is paid only if
ConfirmHold says the seats are ours.
"""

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
    NOT_FOR_ORDERS,
    PAYMENT_ACTION_REQUIRED_SUBJECT,
    PAYMENT_FAILED_SUBJECT,
    PAYMENT_REFUNDED_SUBJECT,
    PAYMENT_SUCCEEDED_SUBJECT,
    REFUND_REQUESTED_SUBJECT,
    PaymentActionRequired,
    PaymentData,
    PaymentFailed,
    PaymentRefunded,
    PaymentSucceeded,
    order_outcome,
    refund_requested,
)
from orders.inventory import HoldSettlement
from orders.models import CancelledEvent, InboxMessage, Order, OrderStatus, OutboxMessage, RefundCause
from orders.worker import PeriodicWorker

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


def peek_id(data: bytes) -> str:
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


def emit_outcome(s: AsyncSession, order: Order, now: datetime) -> None:
    subject, envelope = order_outcome(order, now)
    s.add(OutboxMessage(id=uuid.UUID(envelope["id"]), subject=subject, payload=envelope, traceparent=_traceparent()))


def request_refund(
    s: AsyncSession, order: Order, payment_id: uuid.UUID, cause: RefundCause, message: str | None, now: datetime
) -> None:
    """Moves the order to refunding and asks payments for the money, in the caller's transaction."""
    order.status = OrderStatus.REFUNDING
    order.refund_cause, order.refund_message, order.refund_requested_at = cause, message, now
    envelope = refund_requested(order, payment_id, now)
    s.add(
        OutboxMessage(
            id=uuid.UUID(envelope["id"]),
            subject=REFUND_REQUESTED_SUBJECT,
            payload=envelope,
            traceparent=_traceparent(),
        )
    )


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
        if subject in NOT_FOR_ORDERS:
            return Result(Outcome.ACK, peek_id(data))
        try:
            if subject == PAYMENT_ACTION_REQUIRED_SUBJECT:
                return await self._page_open(PaymentActionRequired.model_validate_json(data))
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
            return Result(Outcome.POISON, peek_id(data), err=e)
        except Exception as e:
            # Inventory or database trouble: the transaction rolled back
            # (inbox row included), so a redelivery starts from scratch.
            return Result(Outcome.RETRY, peek_id(data), err=e)

    async def _apply(self, subject: str, ev: PaymentSucceeded | PaymentFailed | PaymentRefunded) -> Result:
        msg_id, d = str(ev.id), ev.data
        async with self._sessions.begin() as s:
            if not await self._record(s, ev.id, subject):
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
                emit_outcome(s, order, self._clock())
            if changed:
                log.info("order settled", order_id=str(order.id), status=order.status, payment_id=str(d.payment_id))
        return Result(Outcome.ACK, msg_id, duplicate=not changed)

    async def _record(self, s: AsyncSession, message_id: uuid.UUID, subject: str) -> bool:
        recorded = await s.execute(
            insert(InboxMessage)
            .values(message_id=message_id, subject=subject)
            .on_conflict_do_nothing()
            .returning(InboxMessage.message_id)
        )
        return recorded.first() is not None

    async def _page_open(self, ev: PaymentActionRequired) -> Result:
        """The provider's page is ready: the buyer finds its link on the order. One
        that comes after the order ended is dropped, as nobody should pay it."""
        msg_id, d = str(ev.id), ev.data
        async with self._sessions.begin() as s:
            if not await self._record(s, ev.id, PAYMENT_ACTION_REQUIRED_SUBJECT):
                return Result(Outcome.ACK, msg_id, duplicate=True)
            order = await s.get(Order, d.order_id, with_for_update=True)
            if order is None:
                raise PoisonMessageError(f"no order {d.order_id}")
            waiting = order.status == OrderStatus.AWAITING_PAYMENT
            if waiting:
                order.payment_url = d.url
        return Result(Outcome.ACK, msg_id, duplicate=not waiting)

    async def _succeeded(self, s: AsyncSession, order: Order, d: PaymentData) -> bool:
        match order.status:
            case OrderStatus.AWAITING_PAYMENT:
                assert order.hold_id
                order.payment_id = d.payment_id
                if await self._inventory.confirm_hold(hold_id=order.hold_id, buyer_id=order.buyer_id):
                    order.status = OrderStatus.PAID
                else:
                    await self._seats_gone(s, order, d.payment_id)
                return True
            case OrderStatus.EXPIRED:
                order.payment_id = d.payment_id
                await self._seats_gone(s, order, d.payment_id)  # paid too late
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

    async def _seats_gone(self, s: AsyncSession, order: Order, payment_id: uuid.UUID) -> None:
        """Paid for seats that are no longer held: the hold lapsed, or the
        event's cancel released it, which the buyer should read as such."""
        cancelled = await s.get(CancelledEvent, order.event_id)
        cause = RefundCause.EVENT_CANCELLED if cancelled else RefundCause.HOLD_LAPSED
        request_refund(s, order, payment_id, cause, cancelled.reason if cancelled else None, self._clock())


class ExpirySweeper(PeriodicWorker):
    """Expires orders whose hold lapsed without a payment report, and gives
    their seats back. One order per transaction, taken with SKIP LOCKED: a
    payment being applied holds that row's lock, so the sweeper skips it.

    Releasing is a courtesy: inventory's own sweeper frees lapsed holds
    anyway. What matters is that the order stops waiting."""

    name = "expiry"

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
        super().__init__(interval_s=interval_s, batch_size=batch_size)
        self._sessions = sessions
        self._inventory = inventory
        self._grace = timedelta(seconds=grace_s)
        self._clock = clock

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
                emit_outcome(s, order, self._clock())
            log.info("order expired", order_id=str(order.id))
            expired += 1
        return expired
