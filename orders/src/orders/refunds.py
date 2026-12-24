"""What a cancelled event does to its orders (C23, phase 13 task c4; phase 17 task c4).

    paid             --event cancelled, total > 0--> refunding --refunded--> refunded
    paid             --event cancelled, total 0----------------------------> refunded
    awaiting_payment --event cancelled-------------> expired --succeeded (late)--> refunding

catalog's message only records the event in cancelled_events. The rest is a
worker's: pass after pass it takes the paid and the waiting orders of
cancelled events, a batch of each per transaction, with SKIP LOCKED so two
workers share them. An order whose payment lands after the cancel is simply
found on a later pass, so that race needs no lock between the two consumers.
From refunding on, it is the payment saga (saga.py): payments refunds once per
payment and reports back. An expired order makes payments close its page, and
one paid just before that is refunded by the saga.
"""

from collections.abc import Callable
from datetime import UTC, datetime

import structlog
from pydantic import ValidationError
from sqlalchemy import select, update
from sqlalchemy.dialects.postgresql import insert
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from orders.events import EVENT_CANCELLED_SUBJECT, EventCancelled
from orders.models import CancelledEvent, InboxMessage, Order, OrderStatus, RefundCause
from orders.saga import Outcome, PoisonMessageError, Result, emit_outcome, peek_id, request_refund
from orders.worker import PeriodicWorker

log = structlog.get_logger("orders.refunds")


class EventCancellations:
    """Consumes catalog.event.cancelled: records the event, then wakes the worker."""

    def __init__(self, sessions: async_sessionmaker[AsyncSession], *, on_cancelled: Callable[[], None]) -> None:
        self._sessions = sessions
        self._on_cancelled = on_cancelled

    async def process(self, subject: str, data: bytes, *, attempt: int = 1) -> Result:
        try:
            if subject != EVENT_CANCELLED_SUBJECT:
                raise PoisonMessageError(f"unexpected subject {subject}")
            ev = EventCancelled.model_validate_json(data)
        except (ValidationError, PoisonMessageError) as e:
            return Result(Outcome.POISON, peek_id(data), err=e)
        try:
            fresh = await self._record(ev)
        except Exception as e:
            return Result(Outcome.RETRY, str(ev.id), err=e)
        self._on_cancelled()
        return Result(Outcome.ACK, str(ev.id), duplicate=not fresh)

    async def _record(self, ev: EventCancelled) -> bool:
        async with self._sessions.begin() as s:
            seen = await s.execute(
                insert(InboxMessage)
                .values(message_id=ev.id, subject=EVENT_CANCELLED_SUBJECT)
                .on_conflict_do_nothing()
                .returning(InboxMessage.message_id)
            )
            if seen.first() is None:
                return False
            # A cancel is final and catalog announces it once: the first reason stays.
            await s.execute(
                insert(CancelledEvent)
                .values(event_id=ev.data.event_id, reason=ev.data.reason, cancelled_at=ev.time)
                .on_conflict_do_nothing()
            )
        log.info("event cancelled", event_id=str(ev.data.event_id))
        return True


class RefundWorker(PeriodicWorker):
    name = "refunds"

    def __init__(
        self,
        sessions: async_sessionmaker[AsyncSession],
        *,
        interval_s: float = 5,
        batch_size: int = 50,
        clock: Callable[[], datetime] = lambda: datetime.now(UTC),
    ) -> None:
        super().__init__(interval_s=interval_s, batch_size=batch_size)
        self._sessions = sessions
        self._clock = clock

    async def run_once(self) -> int:
        async with self._sessions.begin() as s:
            await self._relabel(s)
            waiting = await self._expire_waiting(s)
            rows = (
                await s.execute(
                    select(Order, CancelledEvent.reason)
                    .join(CancelledEvent, CancelledEvent.event_id == Order.event_id)
                    .where(Order.status == OrderStatus.PAID)
                    .limit(self._batch)
                    .with_for_update(of=Order, skip_locked=True)
                )
            ).all()
            for order, reason in rows:
                if order.payment_id is not None:
                    request_refund(s, order, order.payment_id, RefundCause.EVENT_CANCELLED, reason, self._clock())
                else:  # free (total 0, C18): no money to wait for
                    order.status = OrderStatus.REFUNDED
                    order.refund_cause, order.refund_message = RefundCause.EVENT_CANCELLED, reason
                    order.refund_requested_at = self._clock()
                    emit_outcome(s, order, self._clock())
        if waiting:
            log.info("waiting orders of cancelled events expired", orders=waiting)
        if rows:
            log.info("refunds requested", orders=len(rows))
        return waiting + len(rows)

    async def _expire_waiting(self, s: AsyncSession) -> int:
        """Nobody should pay for these any more. Their holds are not released
        from here: inventory hears of the cancel itself and frees them."""
        orders = (
            await s.scalars(
                select(Order)
                .join(CancelledEvent, CancelledEvent.event_id == Order.event_id)
                .where(Order.status == OrderStatus.AWAITING_PAYMENT)
                .limit(self._batch)
                .with_for_update(of=Order, skip_locked=True)
            )
        ).all()
        for order in orders:
            order.status = OrderStatus.EXPIRED
            emit_outcome(s, order, self._clock())
        return len(orders)

    async def _relabel(self, s: AsyncSession) -> None:
        """inventory may hear of the cancel first: it releases the hold, and a
        payment landing then looks like a lapsed hold until orders hears too.
        Those refunds are the cancel's, with its reason. One asked for before
        the cancel keeps its own cause."""
        await s.execute(
            update(Order)
            .where(
                Order.event_id == CancelledEvent.event_id,
                Order.status.in_([OrderStatus.REFUNDING, OrderStatus.REFUNDED]),
                Order.refund_cause == RefundCause.HOLD_LAPSED,
                Order.refund_requested_at >= CancelledEvent.cancelled_at,
            )
            .values(refund_cause=RefundCause.EVENT_CANCELLED, refund_message=CancelledEvent.reason)
            .execution_options(synchronize_session=False)
        )
