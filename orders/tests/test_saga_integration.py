"""The payment saga and the expiry sweeper against a real Postgres.

Needs ORDERS_TEST_DATABASE_URL. CI sets it and fails the job on any skip."""

import asyncio
import json
import os
import uuid
from datetime import UTC, datetime, timedelta
from typing import Any

import pytest
from sqlalchemy import func, select
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from orders.errors import DependencyUnavailableError
from orders.models import InboxMessage, Order, OrderStatus, OutboxMessage
from orders.saga import ExpirySweeper, Outcome, PaymentSaga

pytestmark = pytest.mark.skipif(
    not os.environ.get("ORDERS_TEST_DATABASE_URL"), reason="ORDERS_TEST_DATABASE_URL not set"
)

ACTION_REQUIRED = "payments.payment.action_required"
SUCCEEDED, FAILED, REFUNDED = "payments.payment.succeeded", "payments.payment.failed", "payments.payment.refunded"


class FakeSettlement:
    def __init__(self, *, confirm: bool = True, delay: float = 0.0) -> None:
        self.confirm = confirm
        self.delay = delay
        self.down = False
        self.confirmed: list[uuid.UUID] = []
        self.released: list[uuid.UUID] = []
        self.entered = asyncio.Event()

    async def confirm_hold(self, *, hold_id: uuid.UUID, buyer_id: str) -> bool:
        self.entered.set()
        await asyncio.sleep(self.delay)
        if self.down:
            raise DependencyUnavailableError("inventory ConfirmHold: UNAVAILABLE")
        self.confirmed.append(hold_id)
        return self.confirm

    async def release_hold(self, *, hold_id: uuid.UUID, buyer_id: str) -> None:
        if self.down:
            raise DependencyUnavailableError("inventory ReleaseHold: UNAVAILABLE")
        self.released.append(hold_id)


async def awaiting(
    sessions: async_sessionmaker[AsyncSession],
    *,
    expires_in: timedelta = timedelta(minutes=10),
    from_hold: bool = False,
) -> Order:
    order = Order(
        id=uuid.uuid4(),
        buyer_id="buyer-1",
        idempotency_key=f"saga-{uuid.uuid4().hex[:12]}",
        request_hash="h",
        event_id=uuid.uuid4(),
        seat_ids=["main-A-1"],
        status=OrderStatus.AWAITING_PAYMENT,
        hold_id=uuid.uuid4(),
        total_cents=5000,
        currency="USD",
        hold_expires_at=datetime.now(UTC) + expires_in,
        from_hold=from_hold,
    )
    async with sessions.begin() as s:
        s.add(order)
    return order


def event(subject: str, order: Order, *, payment_id: uuid.UUID | None = None, **data: Any) -> bytes:
    kind = subject.rsplit(".", 1)[1]
    body: dict[str, Any] = {
        "paymentId": str(payment_id or uuid.uuid5(uuid.NAMESPACE_URL, str(order.id))),
        "orderId": str(order.id),
        "amountCents": order.total_cents,
        "currency": order.currency,
    }
    if subject == FAILED:
        body["reason"] = "declined"
    body.update(data)
    return json.dumps(
        {
            "specversion": "1.0",
            "id": str(uuid.uuid4()),
            "type": f"ticketmesh.payments.payment.{kind}.v1",
            "source": "/payments",
            "time": "2027-01-01T12:00:01Z",
            "data": body,
        }
    ).encode()


async def reload(sessions: async_sessionmaker[AsyncSession], order: Order) -> Order:
    async with sessions() as s:
        found = await s.get(Order, order.id)
    assert found is not None
    return found


async def outbox(sessions: async_sessionmaker[AsyncSession]) -> list[OutboxMessage]:
    async with sessions() as s:
        return list((await s.execute(select(OutboxMessage))).scalars())


async def test_succeeded_confirms_the_hold_and_pays_once(sessions: async_sessionmaker[AsyncSession]) -> None:
    inv = FakeSettlement()
    saga, order = PaymentSaga(sessions, inv), await awaiting(sessions)
    msg = event(SUCCEEDED, order)
    assert (await saga.process(SUCCEEDED, msg)).outcome == Outcome.ACK
    again = await saga.process(SUCCEEDED, msg)
    assert again.outcome == Outcome.ACK and again.duplicate
    paid = await reload(sessions, order)
    assert paid.status == OrderStatus.PAID and paid.payment_id is not None
    assert inv.confirmed == [order.hold_id], "a redelivery must not reach inventory"
    [paid_event] = await outbox(sessions)
    assert paid_event.subject == "orders.order.paid"
    assert paid_event.payload["data"]["buyerId"] == "buyer-1"
    assert paid_event.payload["data"]["paymentId"] == str(paid.payment_id)


async def test_twenty_concurrent_deliveries_confirm_once(sessions: async_sessionmaker[AsyncSession]) -> None:
    inv = FakeSettlement(delay=0.01)
    saga, order = PaymentSaga(sessions, inv), await awaiting(sessions)
    msg = event(SUCCEEDED, order)
    results = await asyncio.gather(*(saga.process(SUCCEEDED, msg) for _ in range(20)))
    assert {r.outcome for r in results} == {Outcome.ACK}
    assert sum(not r.duplicate for r in results) == 1
    assert inv.confirmed == [order.hold_id]
    assert (await reload(sessions, order)).status == OrderStatus.PAID


async def test_lapsed_hold_turns_a_payment_into_a_refund(sessions: async_sessionmaker[AsyncSession]) -> None:
    saga, order = PaymentSaga(sessions, FakeSettlement(confirm=False)), await awaiting(sessions)
    await saga.process(SUCCEEDED, event(SUCCEEDED, order))
    refunding = await reload(sessions, order)
    assert refunding.status == OrderStatus.REFUNDING
    [msg] = await outbox(sessions)
    assert msg.subject == "orders.refund.requested"
    assert msg.payload["data"]["paymentId"] == str(refunding.payment_id)
    assert msg.payload["data"]["amountCents"] == 5000 and msg.payload["data"]["reason"] == "hold_lapsed"

    assert (await saga.process(REFUNDED, event(REFUNDED, order))).outcome == Outcome.ACK
    assert (await reload(sessions, order)).status == OrderStatus.REFUNDED
    subjects = sorted(m.subject for m in await outbox(sessions))
    assert subjects == ["orders.order.refunded", "orders.refund.requested"], "refunding itself is not announced"
    again = await saga.process(REFUNDED, event(REFUNDED, order))
    assert again.outcome == Outcome.ACK and again.duplicate


async def test_failed_releases_the_hold_and_cancels(sessions: async_sessionmaker[AsyncSession]) -> None:
    inv = FakeSettlement()
    saga, order = PaymentSaga(sessions, inv), await awaiting(sessions)
    await saga.process(FAILED, event(FAILED, order, reason="invalid_token"))
    cancelled = await reload(sessions, order)
    assert cancelled.status == OrderStatus.CANCELLED and cancelled.cancellation_reason == "invalid_token"
    assert inv.released == [order.hold_id] and inv.confirmed == []
    [cancelled_event] = await outbox(sessions)
    assert cancelled_event.subject == "orders.order.cancelled"
    assert cancelled_event.payload["data"]["reason"] == "invalid_token"


async def test_a_declined_card_on_an_order_from_a_hold_keeps_the_hold(
    sessions: async_sessionmaker[AsyncSession],
) -> None:
    # Owner's decision (TicketStudio slice c): the buyer may try another card
    # while the countdown lasts, so only Release or the lapse frees the seats.
    inv = FakeSettlement()
    saga, order = PaymentSaga(sessions, inv), await awaiting(sessions, from_hold=True)
    await saga.process(FAILED, event(FAILED, order))
    cancelled = await reload(sessions, order)
    assert cancelled.status == OrderStatus.CANCELLED and cancelled.cancellation_reason == "declined"
    assert inv.released == [] and inv.confirmed == []
    [cancelled_event] = await outbox(sessions)
    assert cancelled_event.subject == "orders.order.cancelled"


async def test_inventory_outage_retries_with_nothing_written(sessions: async_sessionmaker[AsyncSession]) -> None:
    inv = FakeSettlement()
    inv.down = True
    saga, order = PaymentSaga(sessions, inv), await awaiting(sessions)
    msg = event(SUCCEEDED, order)
    assert (await saga.process(SUCCEEDED, msg)).outcome == Outcome.RETRY
    async with sessions() as s:
        assert (await s.execute(select(func.count()).select_from(InboxMessage))).scalar_one() == 0
    assert (await reload(sessions, order)).status == OrderStatus.AWAITING_PAYMENT

    inv.down = False
    assert (await saga.process(SUCCEEDED, msg)).outcome == Outcome.ACK
    assert (await reload(sessions, order)).status == OrderStatus.PAID


async def test_messages_that_cannot_apply_are_poison(sessions: async_sessionmaker[AsyncSession]) -> None:
    saga = PaymentSaga(sessions, FakeSettlement())
    ghost = Order(id=uuid.uuid4(), total_cents=5000, currency="USD")
    assert (await saga.process(SUCCEEDED, event(SUCCEEDED, ghost))).outcome == Outcome.POISON

    order = await awaiting(sessions)
    assert (await saga.process(SUCCEEDED, event(SUCCEEDED, order, amountCents=1))).outcome == Outcome.POISON
    await saga.process(SUCCEEDED, event(SUCCEEDED, order))
    assert (await saga.process(FAILED, event(FAILED, order))).outcome == Outcome.POISON, "paid, then failed?"
    assert (await reload(sessions, order)).status == OrderStatus.PAID


async def test_sweeper_expires_lapsed_orders_and_releases_their_holds(
    sessions: async_sessionmaker[AsyncSession],
) -> None:
    inv = FakeSettlement()
    lapsed = await awaiting(sessions, expires_in=timedelta(seconds=-30))
    within_grace = await awaiting(sessions, expires_in=timedelta(seconds=-1))
    fresh = await awaiting(sessions)
    assert await ExpirySweeper(sessions, inv, grace_s=5).run_once() == 1
    assert (await reload(sessions, lapsed)).status == OrderStatus.EXPIRED
    assert (await reload(sessions, within_grace)).status == OrderStatus.AWAITING_PAYMENT
    assert (await reload(sessions, fresh)).status == OrderStatus.AWAITING_PAYMENT
    assert inv.released == [lapsed.hold_id]
    [expired_event] = await outbox(sessions)
    assert expired_event.subject == "orders.order.expired"
    assert expired_event.payload["data"]["orderId"] == str(lapsed.id)


async def test_late_payments_after_expiry(sessions: async_sessionmaker[AsyncSession]) -> None:
    inv = FakeSettlement()
    paid_late = await awaiting(sessions, expires_in=timedelta(minutes=-1))
    failed_late = await awaiting(sessions, expires_in=timedelta(minutes=-1))
    await ExpirySweeper(sessions, inv, grace_s=0).run_once()
    saga = PaymentSaga(sessions, inv)

    await saga.process(SUCCEEDED, event(SUCCEEDED, paid_late))
    assert (await reload(sessions, paid_late)).status == OrderStatus.REFUNDING, "money taken for lost seats"
    assert inv.confirmed == [], "an expired order must not try to confirm"
    late = await saga.process(FAILED, event(FAILED, failed_late))
    assert late.outcome == Outcome.ACK and late.duplicate
    assert (await reload(sessions, failed_late)).status == OrderStatus.EXPIRED


async def test_sweeper_skips_an_order_whose_payment_is_being_applied(
    sessions: async_sessionmaker[AsyncSession],
) -> None:
    # The payment arrives in the last second of the hold; the sweeper runs
    # while ConfirmHold is in flight. The row lock makes it skip that order.
    inv = FakeSettlement(delay=0.3)
    order = await awaiting(sessions, expires_in=timedelta(seconds=-10))
    saga = PaymentSaga(sessions, inv)
    paying = asyncio.create_task(saga.process(SUCCEEDED, event(SUCCEEDED, order)))
    await inv.entered.wait()
    assert await ExpirySweeper(sessions, inv, grace_s=0).run_once() == 0
    assert (await paying).outcome == Outcome.ACK
    assert (await reload(sessions, order)).status == OrderStatus.PAID
    assert inv.released == []


LINK = "http://localhost:8090/pay/cs_test_1"


def page(order: Order) -> bytes:
    return event(ACTION_REQUIRED, order, url=LINK, expiresAt="2027-01-01T12:10:00Z")


async def test_the_payment_page_waits_on_the_order(sessions: async_sessionmaker[AsyncSession]) -> None:
    saga, order = PaymentSaga(sessions, FakeSettlement()), await awaiting(sessions)
    msg = page(order)
    first, again = await saga.process(ACTION_REQUIRED, msg), await saga.process(ACTION_REQUIRED, msg)
    assert first.outcome == again.outcome == Outcome.ACK and (first.duplicate, again.duplicate) == (False, True)
    waiting = await reload(sessions, order)
    assert waiting.status == OrderStatus.AWAITING_PAYMENT and waiting.payment_page(datetime.now(UTC)) == LINK
    assert await outbox(sessions) == [], "nobody else hears about the link"

    await saga.process(SUCCEEDED, event(SUCCEEDED, order))
    paid = await reload(sessions, order)
    assert paid.status == OrderStatus.PAID and paid.payment_page(datetime.now(UTC)) is None


async def test_a_payment_page_after_the_order_ended_is_dropped(sessions: async_sessionmaker[AsyncSession]) -> None:
    saga = PaymentSaga(sessions, FakeSettlement())
    paid, expired = await awaiting(sessions), await awaiting(sessions, expires_in=timedelta(minutes=-1))
    await saga.process(SUCCEEDED, event(SUCCEEDED, paid))
    await ExpirySweeper(sessions, FakeSettlement(), grace_s=0).run_once()
    for order in (paid, expired):
        late = await saga.process(ACTION_REQUIRED, page(order))
        assert late.outcome == Outcome.ACK and late.duplicate
        assert (await reload(sessions, order)).payment_url is None
    ghost = Order(id=uuid.uuid4(), total_cents=5000, currency="USD")
    lost = await saga.process(ACTION_REQUIRED, page(ghost))
    assert lost.outcome == Outcome.POISON and LINK not in str(lost.err)
