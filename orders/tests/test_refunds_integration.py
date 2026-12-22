"""Refunds for a cancelled event (C23, task c4) against a real Postgres.

Needs ORDERS_TEST_DATABASE_URL. CI sets it and fails the job on any skip."""

import asyncio
import json
import os
import uuid
from datetime import UTC, datetime, timedelta
from typing import Any

import pytest
from sqlalchemy import update
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker
from test_saga_integration import REFUNDED, SUCCEEDED, FakeSettlement, awaiting, event, outbox, reload

from orders.models import CancelledEvent, Order, OrderStatus, RefundCause
from orders.refunds import EventCancellations, RefundWorker
from orders.saga import Outcome, PaymentSaga
from orders.service import EventRefunds, OrderService

pytestmark = pytest.mark.skipif(
    not os.environ.get("ORDERS_TEST_DATABASE_URL"), reason="ORDERS_TEST_DATABASE_URL not set"
)

Sessions = async_sessionmaker[AsyncSession]
CANCELLED = "catalog.event.cancelled"
REASON = "The artist is ill."


def cancel(event_id: uuid.UUID, *, reason: str = REASON, at: datetime | None = None) -> bytes:
    return json.dumps(
        {
            "specversion": "1.0",
            "id": str(uuid.uuid4()),
            "type": "ticketmesh.catalog.event.cancelled.v1",
            "source": "/catalog",
            "time": (at or datetime.now(UTC)).isoformat(),
            "data": {"eventId": str(event_id), "businessId": str(uuid.uuid4()), "version": 3, "reason": reason},
        }
    ).encode()


async def an_order(sessions: Sessions, event_id: uuid.UUID, status: str = OrderStatus.PAID, **kw: Any) -> Order:
    order = await awaiting(sessions)
    values: dict[str, Any] = {"event_id": event_id, "status": status}
    if status in (OrderStatus.PAID, OrderStatus.REFUNDING, OrderStatus.REFUNDED):
        values["payment_id"] = uuid.uuid5(uuid.NAMESPACE_URL, str(order.id))
    async with sessions.begin() as s:
        await s.execute(update(Order).where(Order.id == order.id).values(**values | kw))
    return await reload(sessions, order)


async def record(sessions: Sessions, msg: bytes) -> bool:
    res = await EventCancellations(sessions, on_cancelled=lambda: None).process(CANCELLED, msg)
    assert res.outcome == Outcome.ACK, res.err
    return not res.duplicate


def counts(sessions: Sessions, event_id: uuid.UUID) -> Any:
    return OrderService(sessions, None).event_refunds(event_id)  # type: ignore[arg-type]


async def test_a_cancel_refunds_paid_and_free_orders_once(sessions: Sessions) -> None:
    ev = uuid.uuid4()
    paid, free = await an_order(sessions, ev), await an_order(sessions, ev, total_cents=0, payment_id=None)
    other = await an_order(sessions, uuid.uuid4())
    declined = await an_order(sessions, ev, OrderStatus.CANCELLED, cancellation_reason="declined")
    assert await counts(sessions, ev) == EventRefunds(2, 0, 0), "before the cancel: how many would be refunded"
    assert await counts(sessions, uuid.uuid4()) == EventRefunds(0, 0, 0)

    woken: list[bool] = []
    consumer, worker = EventCancellations(sessions, on_cancelled=lambda: woken.append(True)), RefundWorker(sessions)
    msg = cancel(ev)
    assert (await consumer.process(CANCELLED, msg)).outcome == Outcome.ACK and woken
    assert await worker.run_once() == 2 and await worker.run_once() == 0

    paid, free = await reload(sessions, paid), await reload(sessions, free)
    assert (paid.status, paid.refund_cause, paid.refund_message) == ("refunding", "event_cancelled", REASON)
    assert (free.status, free.refund_cause, free.refund_message) == ("refunded", "event_cancelled", REASON)
    assert (await reload(sessions, other)).status == OrderStatus.PAID
    assert (await reload(sessions, declined)).status == OrderStatus.CANCELLED
    assert await counts(sessions, ev) == EventRefunds(2, 1, 1)
    sent = {m.subject: m.payload["data"] for m in await outbox(sessions)}
    assert set(sent) == {"orders.refund.requested", "orders.order.refunded"}
    asked, told = sent["orders.refund.requested"], sent["orders.order.refunded"]
    assert (asked["orderId"], asked["reason"]) == (str(paid.id), "event_cancelled")
    assert told["orderId"] == str(free.id) and "paymentId" not in told
    assert told["refund"] == {"cause": "event_cancelled", "message": REASON}

    # payments reports back; then the cancel is delivered again, and announced again with another id.
    saga = PaymentSaga(sessions, FakeSettlement())
    assert (await saga.process(REFUNDED, event(REFUNDED, paid))).outcome == Outcome.ACK
    assert (await consumer.process(CANCELLED, msg)).duplicate
    assert await record(sessions, cancel(ev, reason="another"))
    assert await worker.run_once() == 0
    assert await counts(sessions, ev) == EventRefunds(2, 2, 0)
    assert len(await outbox(sessions)) == 3, "one request, two outcomes, nothing twice"
    async with sessions() as s:
        kept = await s.get(CancelledEvent, ev)
    assert kept is not None and kept.reason == REASON


async def test_an_order_paid_after_the_cancel_is_refunded_too(sessions: Sessions) -> None:
    """The two ways it can land: inventory already released its hold, or had sold the seats."""
    ev = uuid.uuid4()
    for confirm in (False, True):
        order = await an_order(sessions, ev, OrderStatus.AWAITING_PAYMENT)
        await record(sessions, cancel(ev))
        await RefundWorker(sessions).run_once()
        assert (await reload(sessions, order)).status == OrderStatus.AWAITING_PAYMENT
        await PaymentSaga(sessions, FakeSettlement(confirm=confirm)).process(SUCCEEDED, event(SUCCEEDED, order))
        assert await RefundWorker(sessions).run_once() == int(confirm)
        got = await reload(sessions, order)
        assert (got.status, got.refund_cause, got.refund_message) == ("refunding", "event_cancelled", REASON)
    requests = [m for m in await outbox(sessions) if m.subject == "orders.refund.requested"]
    assert [m.payload["data"]["reason"] for m in requests] == ["event_cancelled"] * 2


async def test_a_refund_the_cancel_caused_before_orders_heard_of_it(sessions: Sessions) -> None:
    ev, now = uuid.uuid4(), datetime.now(UTC)
    lapsed = {"refund_cause": RefundCause.HOLD_LAPSED}
    before = await an_order(
        sessions, ev, OrderStatus.REFUNDING, refund_requested_at=now - timedelta(minutes=1), **lapsed
    )
    after = await an_order(sessions, ev, OrderStatus.REFUNDED, refund_requested_at=now + timedelta(seconds=1), **lapsed)
    await record(sessions, cancel(ev, at=now))
    await RefundWorker(sessions).run_once()
    assert (await reload(sessions, before)).refund_cause == RefundCause.HOLD_LAPSED
    got = await reload(sessions, after)
    assert (got.refund_cause, got.refund_message) == (RefundCause.EVENT_CANCELLED, REASON)
    assert await counts(sessions, ev) == EventRefunds(1, 1, 0)


async def test_two_workers_share_the_orders(sessions: Sessions) -> None:
    ev = uuid.uuid4()
    for _ in range(30):
        await an_order(sessions, ev)
    await record(sessions, cancel(ev))

    async def drain(w: RefundWorker) -> int:
        total = 0
        while n := await w.run_once():
            total += n
        return total

    done = await asyncio.gather(*(drain(RefundWorker(sessions, batch_size=4)) for _ in range(2)))
    assert sum(done) == 30
    asked = [m.payload["data"]["orderId"] for m in await outbox(sessions)]
    assert len(asked) == len(set(asked)) == 30, "each order asked for its refund once"
    assert await counts(sessions, ev) == EventRefunds(30, 0, 30)


async def test_a_message_it_cannot_read_is_poison(sessions: Sessions) -> None:
    consumer = EventCancellations(sessions, on_cancelled=lambda: None)
    for subject, data in [(CANCELLED, b"{}"), (CANCELLED, cancel(uuid.uuid4(), reason="")), ("catalog.event.x", b"{}")]:
        assert (await consumer.process(subject, data)).outcome == Outcome.POISON
