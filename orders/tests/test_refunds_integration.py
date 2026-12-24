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
    """Before the worker's pass, the two ways it can land: inventory already released its hold, or sold the seats."""
    ev = uuid.uuid4()
    for confirm in (False, True):
        order = await an_order(sessions, ev, OrderStatus.AWAITING_PAYMENT)
        await record(sessions, cancel(ev))
        await PaymentSaga(sessions, FakeSettlement(confirm=confirm)).process(SUCCEEDED, event(SUCCEEDED, order))
        assert await RefundWorker(sessions).run_once() == int(confirm)
        got = await reload(sessions, order)
        assert (got.status, got.refund_cause, got.refund_message) == ("refunding", "event_cancelled", REASON)
    requests = [m for m in await outbox(sessions) if m.subject == "orders.refund.requested"]
    assert [m.payload["data"]["reason"] for m in requests] == ["event_cancelled"] * 2


async def test_a_cancel_ends_its_waiting_orders_once(sessions: Sessions) -> None:
    ev, worker = uuid.uuid4(), RefundWorker(sessions)
    page = "http://localhost:8090/pay/cs_test_1"
    order = await an_order(sessions, ev, OrderStatus.AWAITING_PAYMENT, payment_url=page)
    other = await an_order(sessions, uuid.uuid4(), OrderStatus.AWAITING_PAYMENT, payment_url=page)
    await record(sessions, cancel(ev))
    assert await worker.run_once() == 1 and await worker.run_once() == 0

    order, other = await reload(sessions, order), await reload(sessions, other)
    assert (order.status, order.refund_cause) == ("expired", None)
    assert order.payment_page(datetime.now(UTC)) is None, "its link is nobody's any more"
    assert other.status == OrderStatus.AWAITING_PAYMENT and other.payment_page(datetime.now(UTC)) == page
    [told] = await outbox(sessions)
    assert (told.subject, told.payload["data"]["orderId"]) == ("orders.order.expired", str(order.id))
    assert await counts(sessions, ev) == EventRefunds(0, 0, 0), "nothing was paid"

    # Placed as the cancel arrived: a later pass finds it.
    late = await an_order(sessions, ev, OrderStatus.AWAITING_PAYMENT)
    assert await worker.run_once() == 1
    assert (await reload(sessions, late)).status == OrderStatus.EXPIRED


async def test_who_paid_just_before_the_page_closed_is_refunded(sessions: Sessions) -> None:
    ev = uuid.uuid4()
    order = await an_order(sessions, ev, OrderStatus.AWAITING_PAYMENT)
    await record(sessions, cancel(ev))
    await RefundWorker(sessions).run_once()
    inventory = FakeSettlement()
    assert (await PaymentSaga(sessions, inventory).process(SUCCEEDED, event(SUCCEEDED, order))).outcome == Outcome.ACK
    got = await reload(sessions, order)
    assert (got.status, got.refund_cause, got.refund_message) == ("refunding", "event_cancelled", REASON)
    assert inventory.confirmed == [], "seats of a cancelled event are not sold"
    assert {m.subject for m in await outbox(sessions)} == {"orders.order.expired", "orders.refund.requested"}


async def test_an_order_being_paid_is_left_for_the_next_pass(sessions: Sessions) -> None:
    ev, worker = uuid.uuid4(), RefundWorker(sessions)
    order = await an_order(sessions, ev, OrderStatus.AWAITING_PAYMENT)
    await record(sessions, cancel(ev))
    inventory = FakeSettlement(delay=0.3)
    paying = asyncio.create_task(PaymentSaga(sessions, inventory).process(SUCCEEDED, event(SUCCEEDED, order)))
    await asyncio.wait_for(inventory.entered.wait(), 5)
    assert await worker.run_once() == 0, "its row is locked: neither waited for nor expired"
    assert (await paying).outcome == Outcome.ACK
    assert (await reload(sessions, order)).status == OrderStatus.PAID
    assert await worker.run_once() == 1
    assert (await reload(sessions, order)).status == OrderStatus.REFUNDING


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
        await an_order(sessions, ev, OrderStatus.AWAITING_PAYMENT)
    await record(sessions, cancel(ev))

    async def drain(w: RefundWorker) -> int:
        total = 0
        while n := await w.run_once():
            total += n
        return total

    done = await asyncio.gather(*(drain(RefundWorker(sessions, batch_size=4)) for _ in range(2)))
    assert sum(done) == 60
    sent = await outbox(sessions)
    for subject in ("orders.refund.requested", "orders.order.expired"):
        told = [m.payload["data"]["orderId"] for m in sent if m.subject == subject]
        assert len(told) == len(set(told)) == 30, f"{subject}: each order once"
    assert await counts(sessions, ev) == EventRefunds(30, 0, 30)


async def test_a_message_it_cannot_read_is_poison(sessions: Sessions) -> None:
    consumer = EventCancellations(sessions, on_cancelled=lambda: None)
    for subject, data in [(CANCELLED, b"{}"), (CANCELLED, cancel(uuid.uuid4(), reason="")), ("catalog.event.x", b"{}")]:
        assert (await consumer.process(subject, data)).outcome == Outcome.POISON
