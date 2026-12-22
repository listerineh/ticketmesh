"""Charges, refunds and the outbox against a real Postgres.

Needs PAYMENTS_TEST_DATABASE_URL (postgresql+asyncpg://...). CI sets it and
fails the job if these tests skip."""

import asyncio
import json
import os
import uuid
from collections.abc import AsyncIterator
from pathlib import Path
from typing import Any

import pytest
from alembic import command
from alembic.config import Config
from sqlalchemy import func, select, text
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from payments import db
from payments.models import InboxMessage, OutboxMessage, Payment, PaymentStatus
from payments.outbox import Relay
from payments.processor import Outcome, Processor, payment_id_for
from payments.provider import SimulatedProvider

URL = os.environ.get("PAYMENTS_TEST_DATABASE_URL")
pytestmark = pytest.mark.skipif(not URL, reason="PAYMENTS_TEST_DATABASE_URL not set")

ROOT = Path(__file__).resolve().parents[1]
PLACED = "orders.order.placed"
REFUND = "orders.refund.requested"


@pytest.fixture
async def sessions() -> AsyncIterator[async_sessionmaker[AsyncSession]]:
    assert URL
    engine = db.engine(URL)
    async with engine.begin() as conn:
        await conn.execute(text("DROP TABLE IF EXISTS payments, inbox, outbox, alembic_version CASCADE"))
    cfg = Config(str(ROOT / "alembic.ini"))
    cfg.set_main_option("script_location", str(ROOT / "migrations"))
    cfg.attributes["url"] = URL
    # Alembic's env.py runs its own event loop; keep it off ours.
    await asyncio.to_thread(command.upgrade, cfg, "head")
    await asyncio.to_thread(command.upgrade, cfg, "head")  # idempotent: second run is a no-op
    yield db.sessions(engine)
    await engine.dispose()


def placed(order_id: uuid.UUID, token: str | None = "tok_ok", msg_id: uuid.UUID | None = None) -> bytes:
    data: dict[str, Any] = {
        "orderId": str(order_id),
        "buyerId": "buyer-1",
        "eventId": str(uuid.uuid4()),
        "holdId": str(uuid.uuid4()),
        "seatIds": ["main-A-1"],
        "totalCents": 5000,
        "currency": "USD",
        "holdExpiresAt": "2027-01-01T12:10:00Z",
    }
    if token:
        data["paymentToken"] = token
    return json.dumps(
        {
            "specversion": "1.0",
            "id": str(msg_id or uuid.uuid4()),
            "type": "ticketmesh.orders.order.placed.v1",
            "source": "/orders",
            "time": "2027-01-01T12:00:00Z",
            "data": data,
        }
    ).encode()


def refund(
    order_id: uuid.UUID, amount: int = 5000, payment_id: uuid.UUID | None = None, reason: str = "hold_lapsed"
) -> bytes:
    return json.dumps(
        {
            "specversion": "1.0",
            "id": str(uuid.uuid4()),
            "type": "ticketmesh.orders.refund.requested.v1",
            "source": "/orders",
            "time": "2027-01-01T12:20:00Z",
            "data": {
                "orderId": str(order_id),
                "paymentId": str(payment_id or payment_id_for(order_id)),
                "amountCents": amount,
                "currency": "USD",
                "reason": reason,
            },
        }
    ).encode()


async def count(sessions: async_sessionmaker[AsyncSession], model: Any) -> int:
    async with sessions() as s:
        return int((await s.execute(select(func.count()).select_from(model))).scalar_one())


async def outbox(sessions: async_sessionmaker[AsyncSession]) -> list[OutboxMessage]:
    async with sessions() as s:
        return list((await s.execute(select(OutboxMessage).order_by(OutboxMessage.created_at))).scalars())


async def stored(sessions: async_sessionmaker[AsyncSession], order_id: uuid.UUID) -> Payment:
    async with sessions() as s:
        return (await s.execute(select(Payment).where(Payment.order_id == order_id))).scalar_one()


async def test_approved_charge_then_redelivery(sessions: async_sessionmaker[AsyncSession]) -> None:
    provider = SimulatedProvider()
    p, order = Processor(sessions, provider), uuid.uuid4()
    msg = placed(order)
    first = await p.process(PLACED, msg)
    assert first.outcome == Outcome.ACK and not first.duplicate

    again = await p.process(PLACED, msg)
    assert again.outcome == Outcome.ACK and again.duplicate
    assert provider.charge_calls == 1, "a redelivery must not reach the provider"

    pay = await stored(sessions, order)
    assert pay.status == PaymentStatus.SUCCEEDED and pay.id == payment_id_for(order) and pay.amount_cents == 5000
    [ev] = await outbox(sessions)
    assert ev.subject == "payments.payment.succeeded" and ev.payload["data"]["paymentId"] == str(pay.id)


async def test_another_event_for_the_same_order_charges_once(sessions: async_sessionmaker[AsyncSession]) -> None:
    provider = SimulatedProvider()
    p, order = Processor(sessions, provider), uuid.uuid4()
    await p.process(PLACED, placed(order))
    second = await p.process(PLACED, placed(order))  # a new message id, same order
    assert second.outcome == Outcome.ACK and second.duplicate
    assert await count(sessions, Payment) == 1 and await count(sessions, OutboxMessage) == 1
    assert await count(sessions, InboxMessage) == 2


@pytest.mark.parametrize(("token", "reason"), [("tok_declined", "declined"), (None, "invalid_token")])
async def test_refused_charge_emits_failed(
    sessions: async_sessionmaker[AsyncSession], token: str | None, reason: str
) -> None:
    order = uuid.uuid4()
    assert (await Processor(sessions, SimulatedProvider()).process(PLACED, placed(order, token))).outcome == Outcome.ACK
    pay = await stored(sessions, order)
    assert pay.status == PaymentStatus.FAILED and pay.failure_reason == reason
    [ev] = await outbox(sessions)
    assert ev.subject == "payments.payment.failed" and ev.payload["data"]["reason"] == reason


async def test_flaky_provider_retries_without_side_effects(sessions: async_sessionmaker[AsyncSession]) -> None:
    p, order = Processor(sessions, SimulatedProvider()), uuid.uuid4()
    msg = placed(order, "tok_flaky")
    for attempt in (1, 2):
        res = await p.process(PLACED, msg, attempt=attempt)
        assert res.outcome == Outcome.RETRY
    assert await count(sessions, InboxMessage) == 0, "a retried message must not be marked as processed"
    assert await count(sessions, Payment) == 0
    assert (await p.process(PLACED, msg, attempt=3)).outcome == Outcome.ACK
    assert (await stored(sessions, order)).status == PaymentStatus.SUCCEEDED


async def test_fifty_concurrent_deliveries_make_one_payment(sessions: async_sessionmaker[AsyncSession]) -> None:
    p, order = Processor(sessions, SimulatedProvider()), uuid.uuid4()
    msg = placed(order)
    results = await asyncio.gather(*(p.process(PLACED, msg) for _ in range(50)))
    assert {r.outcome for r in results} == {Outcome.ACK}
    assert sum(not r.duplicate for r in results) == 1
    assert await count(sessions, Payment) == 1
    assert await count(sessions, OutboxMessage) == 1, "the event must be emitted exactly once"


@pytest.mark.parametrize("reason", ["hold_lapsed", "event_cancelled"])
async def test_refund_moves_succeeded_to_refunded_once(sessions: async_sessionmaker[AsyncSession], reason: str) -> None:
    provider = SimulatedProvider()
    p, order = Processor(sessions, provider), uuid.uuid4()
    await p.process(PLACED, placed(order))
    msg = refund(order, reason=reason)
    assert (await p.process(REFUND, msg)).outcome == Outcome.ACK
    again = await p.process(REFUND, msg)
    assert again.outcome == Outcome.ACK and again.duplicate
    other = await p.process(REFUND, refund(order, reason=reason))  # a second request, new message id
    assert other.outcome == Outcome.ACK and other.duplicate
    assert provider.refund_calls == 1
    assert (await stored(sessions, order)).status == PaymentStatus.REFUNDED
    assert [m.subject for m in await outbox(sessions)] == ["payments.payment.succeeded", "payments.payment.refunded"]


async def test_refunds_that_cannot_apply_are_poison(sessions: async_sessionmaker[AsyncSession]) -> None:
    p = Processor(sessions, SimulatedProvider())
    unknown = await p.process(REFUND, refund(uuid.uuid4()))
    assert unknown.outcome == Outcome.POISON

    declined = uuid.uuid4()
    await p.process(PLACED, placed(declined, "tok_declined"))
    assert (await p.process(REFUND, refund(declined))).outcome == Outcome.POISON

    paid = uuid.uuid4()
    await p.process(PLACED, placed(paid))
    assert (await p.process(REFUND, refund(paid, amount=1))).outcome == Outcome.POISON
    assert (await stored(sessions, paid)).status == PaymentStatus.SUCCEEDED


class FakePublisher:
    def __init__(self) -> None:
        self.sent: list[str] = []

    async def publish(self, subject: str, payload: bytes, *, msg_id: str, headers: dict[str, str]) -> None:
        self.sent.append(msg_id)


async def test_relay_publishes_payment_events(sessions: async_sessionmaker[AsyncSession]) -> None:
    p = Processor(sessions, SimulatedProvider())
    for _ in range(3):
        await p.process(PLACED, placed(uuid.uuid4()))
    pub = FakePublisher()
    assert await Relay(sessions, pub).run_once() == 3
    assert await Relay(sessions, pub).run_once() == 0
    assert sorted(pub.sent) == sorted(str(m.id) for m in await outbox(sessions))
