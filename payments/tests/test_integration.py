"""Charges, refunds and the outbox against a real Postgres.

Needs PAYMENTS_TEST_DATABASE_URL (postgresql+asyncpg://...). CI sets it and
fails the job if these tests skip."""

import asyncio
import json
import os
import uuid
from collections.abc import AsyncIterator
from datetime import UTC, datetime, timedelta
from pathlib import Path
from typing import Any

import pytest
from alembic import command
from alembic.config import Config
from sqlalchemy import func, select, text
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker
from structlog.testing import capture_logs

from payments import db
from payments.checker import Checker
from payments.models import InboxMessage, OutboxMessage, Payment, PaymentStatus
from payments.outbox import Relay
from payments.processor import (
    Outcome,
    PaidEvent,
    Processor,
    RefundEvent,
    RefusedEvent,
    WebhookMismatchError,
    payment_id_for,
)
from payments.providers import (
    PaidSession,
    ProviderUnavailableError,
    Refund,
    RefundStatus,
    Session,
    SessionRequest,
    SessionStatus,
    SessionView,
)
from payments.providers.tokens import SimulatedProvider

URL = os.environ.get("PAYMENTS_TEST_DATABASE_URL")
pytestmark = pytest.mark.skipif(not URL, reason="PAYMENTS_TEST_DATABASE_URL not set")

ROOT = Path(__file__).resolve().parents[1]
PLACED = "orders.order.placed"
EXPIRED = "orders.order.expired"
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


def placed(order_id: uuid.UUID, token: str | None = "tok_ok", msg_id: uuid.UUID | None = None, **more: Any) -> bytes:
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
    data.update(more)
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


def expired(order_id: uuid.UUID) -> bytes:
    return json.dumps(
        {
            "specversion": "1.0",
            "id": str(uuid.uuid4()),
            "type": "ticketmesh.orders.order.expired.v1",
            "source": "/orders",
            "time": "2027-01-01T12:10:05Z",
            "data": {"orderId": str(order_id)},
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


# --- The provider's own page (C27, C28) ---

BEFORE_THE_HOLD_ENDS = datetime(2027, 1, 1, 12, 1, tzinfo=UTC)
CHECKOUT = {"returnUrl": "http://localhost:5173/es/orders/{orderId}", "locale": "es"}


class FakeHosted:
    """One session per payment id, as the idempotency key makes it at the provider."""

    def __init__(self) -> None:
        self.requests: list[SessionRequest] = []
        self.refunds: list[str] = []
        self.closed: list[str] = []
        self.read: list[str] = []
        self.ended: dict[str, SessionView] = {}  # by session: how it ended, once it has
        self.down = False
        self.refund_status = RefundStatus.SUCCEEDED

    async def open_session(self, request: SessionRequest) -> Session:
        self.requests.append(request)
        await asyncio.sleep(0)
        if self.down:
            raise ProviderUnavailableError("timeout")
        return Session(ref=f"cs_{request.payment_id}", url=f"http://psp.test/pay/{request.payment_id}")

    def buyer_pays(self, order_id: uuid.UUID) -> bool:
        paid = PaidSession(**{k: v for k, v in paid_fields(order_id).items() if not k.startswith("event_")})
        view = self.ended.setdefault(paid.session_ref, SessionView(SessionStatus.PAID, paid))
        return view.status == SessionStatus.PAID

    async def read_session(self, ref: str) -> SessionView:
        self.read.append(ref)
        await asyncio.sleep(0)
        return self.ended.get(ref, SessionView(SessionStatus.OPEN))

    async def close_session(self, ref: str) -> SessionView:
        self.closed.append(ref)
        await asyncio.sleep(0)
        if self.down:
            raise ProviderUnavailableError("timeout")
        return self.ended.setdefault(ref, SessionView(SessionStatus.EXPIRED))

    async def refund(self, *, idempotency_key: str, charge_ref: str, amount_cents: int) -> Refund:
        self.refunds.append(charge_ref)
        await asyncio.sleep(0)
        if self.down:
            raise ProviderUnavailableError("timeout")
        return a_refund(self.refund_status)

    async def read_refund(self, ref: str) -> Refund:
        self.read.append(ref)
        return a_refund(self.refund_status, ref)


def a_refund(status: RefundStatus, ref: str = "re_1") -> Refund:
    return Refund(ref=ref, payment_ref="pi_1", amount_cents=5000, currency="USD", status=status)


def refund_said(status: RefundStatus, event_id: str, ref: str = "re_1", **change: Any) -> RefundEvent:
    fields = {"ref": ref, "payment_ref": "pi_1", "amount_cents": 5000, "currency": "USD", "status": status}
    return RefundEvent(event_id=event_id, event_type="refund.updated", **{**fields, **change})


def hosted_processor(
    sessions: async_sessionmaker[AsyncSession], provider: FakeHosted, now: datetime = BEFORE_THE_HOLD_ENDS
) -> Processor:
    return Processor(sessions, None, hosted=provider, return_origins=["http://localhost:5173"], clock=lambda: now)


def paid_fields(order_id: uuid.UUID, event_id: str = "evt_1") -> dict[str, Any]:
    payment_id = payment_id_for(order_id)
    return {
        "event_id": event_id,
        "event_type": "checkout.session.completed",
        "session_ref": f"cs_{payment_id}",
        "payment_id": str(payment_id),
        "payment_ref": "pi_1",
        "amount_cents": 5000,
        "currency": "USD",
    }


def paid_session(order_id: uuid.UUID, event_id: str = "evt_1", **change: Any) -> PaidEvent:
    return PaidEvent(**{**paid_fields(order_id, event_id), **change})


async def test_checkout_opens_one_session_and_waits(sessions: async_sessionmaker[AsyncSession]) -> None:
    provider, order = FakeHosted(), uuid.uuid4()
    p = hosted_processor(sessions, provider)
    msg = placed(order, None, checkout=CHECKOUT, eventName="Noche de jazz")
    first = await p.process(PLACED, msg)
    assert first.outcome == Outcome.ACK and not first.duplicate
    assert (await p.process(PLACED, msg)).duplicate
    assert (await p.process(PLACED, placed(order, None, checkout=CHECKOUT))).duplicate, "another message, same order"

    [sent] = provider.requests
    assert sent.description == "Noche de jazz" and sent.locale == "es" and sent.amount_cents == 5000
    assert sent.cancel_url == f"http://localhost:5173/es/orders/{order}"
    assert sent.success_url == sent.cancel_url + "?payment=done"
    assert sent.expires_at == datetime(2027, 1, 1, 12, 41, tzinfo=UTC)

    pay = await stored(sessions, order)
    assert pay.status == PaymentStatus.PENDING and pay.session_ref == f"cs_{pay.id}" and pay.provider_ref is None
    [ev] = await outbox(sessions)
    assert ev.subject == "payments.payment.action_required"
    assert ev.payload["data"]["url"] == f"http://psp.test/pay/{pay.id}"
    assert ev.payload["data"]["expiresAt"] == "2027-01-01T12:10:00Z"


async def test_twenty_deliveries_of_a_checkout_ask_for_one_link(sessions: async_sessionmaker[AsyncSession]) -> None:
    provider, order = FakeHosted(), uuid.uuid4()
    p = hosted_processor(sessions, provider)
    msg = placed(order, None, checkout=CHECKOUT)
    results = await asyncio.gather(*(p.process(PLACED, msg) for _ in range(20)))
    assert {r.outcome for r in results} == {Outcome.ACK} and sum(not r.duplicate for r in results) == 1
    assert len({r.payment_id for r in provider.requests}) == 1
    assert await count(sessions, Payment) == 1 and await count(sessions, OutboxMessage) == 1


async def test_a_provider_that_is_down_leaves_a_pending_payment_to_retry(
    sessions: async_sessionmaker[AsyncSession],
) -> None:
    provider, order = FakeHosted(), uuid.uuid4()
    p, msg = hosted_processor(sessions, provider), placed(order, None, checkout=CHECKOUT)
    provider.down = True
    assert (await p.process(PLACED, msg)).outcome == Outcome.RETRY
    assert (await stored(sessions, order)).status == PaymentStatus.PENDING
    assert await count(sessions, InboxMessage) == 0
    provider.down = False
    again = await p.process(PLACED, msg, attempt=2)
    assert again.outcome == Outcome.ACK and not again.duplicate
    assert provider.requests[0] == provider.requests[1], "a retry must send the same request"


async def test_what_never_reaches_the_provider(sessions: async_sessionmaker[AsyncSession]) -> None:
    provider = FakeHosted()
    p = hosted_processor(sessions, provider)
    elsewhere = {**CHECKOUT, "returnUrl": "https://evil.example/{orderId}"}
    assert (await p.process(PLACED, placed(uuid.uuid4(), None, checkout=elsewhere))).outcome == Outcome.POISON
    small = placed(uuid.uuid4(), None, checkout=CHECKOUT, totalCents=49)
    assert (await p.process(PLACED, small)).outcome == Outcome.POISON
    unset = Processor(sessions, SimulatedProvider())
    assert (await unset.process(PLACED, placed(uuid.uuid4(), None, checkout=CHECKOUT))).outcome == Outcome.POISON

    late = hosted_processor(sessions, provider, now=datetime(2027, 1, 1, 12, 10, tzinfo=UTC))
    assert (await late.process(PLACED, placed(uuid.uuid4(), None, checkout=CHECKOUT))).outcome == Outcome.ACK
    assert provider.requests == [] and await count(sessions, Payment) == 0


async def test_tokens_are_refused_when_they_are_off(sessions: async_sessionmaker[AsyncSession]) -> None:
    order = uuid.uuid4()
    assert (await hosted_processor(sessions, FakeHosted()).process(PLACED, placed(order))).outcome == Outcome.ACK
    pay = await stored(sessions, order)
    assert pay.status == PaymentStatus.FAILED and pay.failure_reason == "invalid_token" and pay.provider_ref is None


async def test_twenty_webhooks_make_one_payment(sessions: async_sessionmaker[AsyncSession]) -> None:
    order = uuid.uuid4()
    p = hosted_processor(sessions, FakeHosted())
    await p.process(PLACED, placed(order, None, checkout=CHECKOUT))
    # The same event ten times, and ten other events about the same session.
    ids = ["evt_1"] * 10 + [f"evt_other_{i}" for i in range(10)]
    done = await asyncio.gather(*(p.settle(paid_session(order, i)) for i in ids))
    assert done.count(True) == 1
    pay = await stored(sessions, order)
    assert pay.status == PaymentStatus.SUCCEEDED and pay.provider_ref == "pi_1"
    assert [m.subject for m in await outbox(sessions)] == [
        "payments.payment.action_required",
        "payments.payment.succeeded",
    ]


async def test_a_webhook_before_the_session_is_saved(sessions: async_sessionmaker[AsyncSession]) -> None:
    """The buyer pays between the provider's answer and our second write."""
    order = uuid.uuid4()

    class Fast(FakeHosted):
        async def open_session(self, request: SessionRequest) -> Session:
            session = await super().open_session(request)
            assert await p.settle(paid_session(order))
            return session

    p = hosted_processor(sessions, Fast())
    res = await p.process(PLACED, placed(order, None, checkout=CHECKOUT))
    assert res.outcome == Outcome.ACK and res.duplicate
    assert (await stored(sessions, order)).status == PaymentStatus.SUCCEEDED
    assert [m.subject for m in await outbox(sessions)] == ["payments.payment.succeeded"], "no link to a paid page"


async def test_a_webhook_that_does_not_fit_changes_nothing(sessions: async_sessionmaker[AsyncSession]) -> None:
    order = uuid.uuid4()
    p = hosted_processor(sessions, FakeHosted())
    await p.process(PLACED, placed(order, None, checkout=CHECKOUT))
    for wrong in (
        paid_session(uuid.uuid4()),
        paid_session(order, payment_id=""),
        paid_session(order, session_ref="cs_other"),
        paid_session(order, amount_cents=1),
        paid_session(order, currency="EUR"),
    ):
        with pytest.raises(WebhookMismatchError):
            await p.settle(wrong)
    assert (await stored(sessions, order)).status == PaymentStatus.PENDING
    assert await count(sessions, InboxMessage) == 1, "a refused webhook must be read again when it comes back"
    assert await p.settle(paid_session(order)), "the same event id, now right"


async def test_a_hosted_payment_is_refunded_where_it_was_paid(sessions: async_sessionmaker[AsyncSession]) -> None:
    provider, order = FakeHosted(), uuid.uuid4()
    p = hosted_processor(sessions, provider)
    await p.process(PLACED, placed(order, None, checkout=CHECKOUT))
    assert (await p.process(REFUND, refund(order))).outcome == Outcome.POISON, "nothing was paid yet"
    await p.settle(paid_session(order))
    msg = refund(order)
    assert (await p.process(REFUND, msg)).outcome == Outcome.ACK
    assert (await p.process(REFUND, msg)).duplicate
    assert provider.refunds == ["pi_1"]
    assert (await stored(sessions, order)).status == PaymentStatus.REFUNDED


async def subjects(sessions: async_sessionmaker[AsyncSession]) -> list[str]:
    return [m.subject.removeprefix("payments.payment.") for m in await outbox(sessions)]


async def test_an_expired_order_closes_its_page_once(sessions: async_sessionmaker[AsyncSession]) -> None:
    provider, order = FakeHosted(), uuid.uuid4()
    p = hosted_processor(sessions, provider)
    await p.process(PLACED, placed(order, None, checkout=CHECKOUT))
    msg = expired(order)
    provider.down = True
    assert (await p.process(EXPIRED, msg)).outcome == Outcome.RETRY
    assert (await stored(sessions, order)).status == PaymentStatus.PENDING, "the page may still be open"
    provider.down = False
    first = await p.process(EXPIRED, msg, attempt=2)
    assert first.outcome == Outcome.ACK and not first.duplicate
    assert (await p.process(EXPIRED, msg)).duplicate
    assert (await p.process(EXPIRED, expired(order))).outcome == Outcome.ACK, "another message, same order"
    assert len(provider.closed) == 2, "one try that failed and one that closed it"
    assert (await stored(sessions, order)).status == PaymentStatus.EXPIRED
    assert await subjects(sessions) == ["action_required"], "the order has already expired: nobody needs to hear"
    assert (await p.process(REFUND, refund(order))).outcome == Outcome.POISON, "nobody paid"


async def test_a_buyer_who_paid_first_is_settled_and_can_be_refunded(
    sessions: async_sessionmaker[AsyncSession],
) -> None:
    provider, order = FakeHosted(), uuid.uuid4()
    p = hosted_processor(sessions, provider)
    await p.process(PLACED, placed(order, None, checkout=CHECKOUT))
    provider.buyer_pays(order)
    assert (await p.process(EXPIRED, expired(order))).outcome == Outcome.ACK
    assert (await stored(sessions, order)).status == PaymentStatus.SUCCEEDED
    assert not await p.settle(paid_session(order)), "its webhook, late, has nothing left to do"
    assert await subjects(sessions) == ["action_required", "succeeded"]
    assert (await p.process(REFUND, refund(order))).outcome == Outcome.ACK and provider.refunds == ["pi_1"]


async def test_money_for_an_expired_payment_still_counts(sessions: async_sessionmaker[AsyncSession]) -> None:
    order = uuid.uuid4()
    p = hosted_processor(sessions, FakeHosted())
    await p.process(PLACED, placed(order, None, checkout=CHECKOUT))
    await p.process(EXPIRED, expired(order))
    assert await p.settle(paid_session(order))
    assert (await stored(sessions, order)).status == PaymentStatus.SUCCEEDED
    assert await subjects(sessions) == ["action_required", "succeeded"]


async def test_twenty_times_a_close_races_a_webhook(sessions: async_sessionmaker[AsyncSession]) -> None:
    provider = FakeHosted()
    p = hosted_processor(sessions, provider)

    async def buyer(order: uuid.UUID, late: int) -> None:
        for _ in range(late):
            await asyncio.sleep(0.001)
        if provider.buyer_pays(order):
            await p.settle(paid_session(order, f"evt_{order}"))

    orders = [uuid.uuid4() for _ in range(20)]
    for i, order in enumerate(orders):
        await p.process(PLACED, placed(order, None, checkout=CHECKOUT))
        res, _ = await asyncio.gather(p.process(EXPIRED, expired(order)), buyer(order, i % 10))
        assert res.outcome == Outcome.ACK
        paid = provider.ended[f"cs_{payment_id_for(order)}"].status == SessionStatus.PAID
        want = PaymentStatus.SUCCEEDED if paid else PaymentStatus.EXPIRED
        assert (await stored(sessions, order)).status == want, "we say what the provider says"
        sent = [m for m in await outbox(sessions) if m.payload["data"]["orderId"] == str(order)]
        assert sum(m.subject == "payments.payment.succeeded" for m in sent) == int(paid)


async def test_an_order_that_expires_before_it_has_a_page(sessions: async_sessionmaker[AsyncSession]) -> None:
    provider = FakeHosted()
    p = hosted_processor(sessions, provider)
    # No payment at all: a free order, or a message that overtook its order's.
    assert (await p.process(EXPIRED, expired(uuid.uuid4()))).outcome == Outcome.ACK

    # The provider never answered, so no session was saved.
    order = uuid.uuid4()
    msg = placed(order, None, checkout=CHECKOUT)
    provider.down = True
    assert (await p.process(PLACED, msg)).outcome == Outcome.RETRY
    assert (await p.process(EXPIRED, expired(order))).outcome == Outcome.ACK
    assert (await stored(sessions, order)).status == PaymentStatus.EXPIRED and provider.closed == []
    provider.down = False
    assert (await p.process(PLACED, msg, attempt=2)).duplicate
    assert await subjects(sessions) == [], "no link to an order that is over"


async def test_an_order_that_expires_while_its_page_opens(sessions: async_sessionmaker[AsyncSession]) -> None:
    order = uuid.uuid4()

    class Slow(FakeHosted):
        async def open_session(self, request: SessionRequest) -> Session:
            session = await super().open_session(request)
            assert (await p.process(EXPIRED, expired(order))).outcome == Outcome.ACK
            return session

    p = hosted_processor(sessions, Slow())
    assert (await p.process(PLACED, placed(order, None, checkout=CHECKOUT))).duplicate
    assert (await stored(sessions, order)).status == PaymentStatus.EXPIRED
    assert await subjects(sessions) == [], "the link reached nobody"


def checker(
    sessions: async_sessionmaker[AsyncSession], p: Processor, provider: FakeHosted, *, in_s: float = 61
) -> Checker:
    """One that runs `in_s` seconds from now: a payment is created at the database's time."""
    now = datetime.now(UTC) + timedelta(seconds=in_s)
    return Checker(sessions, provider, p.conclude, p.follow, pause_s=0, clock=lambda: now)


async def test_a_lost_webhook_is_found_by_asking(sessions: async_sessionmaker[AsyncSession]) -> None:
    provider, order = FakeHosted(), uuid.uuid4()
    p = hosted_processor(sessions, provider)
    await p.process(PLACED, placed(order, None, checkout=CHECKOUT))
    provider.buyer_pays(order)
    assert await checker(sessions, p, provider, in_s=55).run_once() == 0, "its webhook may still be on its way"
    with capture_logs() as logs:
        assert await checker(sessions, p, provider).run_once() == 1
    pay = await stored(sessions, order)
    assert pay.status == PaymentStatus.SUCCEEDED and pay.provider_ref == "pi_1"
    assert [e["by"] for e in logs if e["event"] == "payment settled"] == ["check"]
    assert not await p.settle(paid_session(order)), "the webhook, after all"
    assert await subjects(sessions) == ["action_required", "succeeded"]
    assert await checker(sessions, p, provider, in_s=600).run_once() == 0, "it has ended: nobody asks again"


async def test_every_settled_payment_says_who_found_out(sessions: async_sessionmaker[AsyncSession]) -> None:
    provider = FakeHosted()
    p = hosted_processor(sessions, provider)
    first, second = uuid.uuid4(), uuid.uuid4()
    for order in (first, second):
        await p.process(PLACED, placed(order, None, checkout=CHECKOUT))
        provider.buyer_pays(order)
    with capture_logs() as logs:
        await p.settle(paid_session(first))
        await p.settle(paid_session(first, "evt_again"))
        await p.process(EXPIRED, expired(second))
    assert [e["by"] for e in logs if e["event"] == "payment settled"] == ["webhook", "close"]


async def test_an_open_page_is_asked_about_again_later(sessions: async_sessionmaker[AsyncSession]) -> None:
    provider, order = FakeHosted(), uuid.uuid4()
    p = hosted_processor(sessions, provider)
    await p.process(PLACED, placed(order, None, checkout=CHECKOUT))
    asked = [await checker(sessions, p, provider, in_s=s).run_once() for s in (61, 80, 95)]
    assert asked == [1, 0, 1], "every 30 s"
    assert (await stored(sessions, order)).status == PaymentStatus.PENDING


async def test_sessions_that_ended_unpaid_end_their_payment(sessions: async_sessionmaker[AsyncSession]) -> None:
    provider = FakeHosted()
    p = hosted_processor(sessions, provider)
    closed, forgotten = uuid.uuid4(), uuid.uuid4()
    for order, status in ((closed, SessionStatus.EXPIRED), (forgotten, SessionStatus.UNKNOWN)):
        await p.process(PLACED, placed(order, None, checkout=CHECKOUT))
        provider.ended[f"cs_{payment_id_for(order)}"] = SessionView(status)
    with capture_logs() as logs:
        assert await checker(sessions, p, provider).run_once() == 2
    for order in (closed, forgotten):
        assert (await stored(sessions, order)).status == PaymentStatus.EXPIRED
    errors = [e["payment_id"] for e in logs if e["log_level"] == "error"]
    assert errors == [str(payment_id_for(forgotten))], "a provider that forgets is worth a look"
    assert await p.settle(paid_session(forgotten)), "if its money comes after all, it counts"


async def test_an_expired_order_whose_session_is_unknown(sessions: async_sessionmaker[AsyncSession]) -> None:
    provider, order = FakeHosted(), uuid.uuid4()
    p = hosted_processor(sessions, provider)
    await p.process(PLACED, placed(order, None, checkout=CHECKOUT))
    provider.ended[f"cs_{payment_id_for(order)}"] = SessionView(SessionStatus.UNKNOWN)
    assert (await p.process(EXPIRED, expired(order))).outcome == Outcome.ACK, "not a dead letter"
    assert (await stored(sessions, order)).status == PaymentStatus.EXPIRED


async def test_replicas_never_ask_about_the_same_payment(sessions: async_sessionmaker[AsyncSession]) -> None:
    provider = FakeHosted()
    p = hosted_processor(sessions, provider)
    for _ in range(30):
        await p.process(PLACED, placed(uuid.uuid4(), None, checkout=CHECKOUT))
    asked = await asyncio.gather(*(checker(sessions, p, provider).run_once() for _ in range(3)))
    assert sum(asked) == 30 and len(set(provider.read)) == 30, asked


async def test_the_least_recently_asked_goes_first(sessions: async_sessionmaker[AsyncSession]) -> None:
    provider = FakeHosted()
    p = hosted_processor(sessions, provider)
    old, new = uuid.uuid4(), uuid.uuid4()
    await p.process(PLACED, placed(old, None, checkout=CHECKOUT))
    await checker(sessions, p, provider).run_once()
    await p.process(PLACED, placed(new, None, checkout=CHECKOUT))
    provider.read.clear()
    await checker(sessions, p, provider, in_s=120).run_once()
    assert provider.read == [f"cs_{payment_id_for(o)}" for o in (new, old)]


async def test_a_paid_session_that_does_not_fit_changes_nothing(sessions: async_sessionmaker[AsyncSession]) -> None:
    provider, order = FakeHosted(), uuid.uuid4()
    p = hosted_processor(sessions, provider)
    await p.process(PLACED, placed(order, None, checkout=CHECKOUT))
    wrong = PaidSession(f"cs_{payment_id_for(order)}", str(payment_id_for(order)), "pi_1", 1, "USD")
    provider.ended[wrong.session_ref] = SessionView(SessionStatus.PAID, wrong)
    assert await checker(sessions, p, provider).run_once() == 1
    assert (await stored(sessions, order)).status == PaymentStatus.PENDING
    assert await subjects(sessions) == ["action_required"]


# --- Refunded means the provider gave the money back (F7 slice c) ---


async def paid_order(sessions: async_sessionmaker[AsyncSession], provider: FakeHosted) -> tuple[Processor, uuid.UUID]:
    order = uuid.uuid4()
    p = hosted_processor(sessions, provider)
    await p.process(PLACED, placed(order, None, checkout=CHECKOUT))
    await p.settle(paid_session(order))
    return p, order


async def test_a_refund_that_waits_is_not_refunded_yet(sessions: async_sessionmaker[AsyncSession]) -> None:
    provider = FakeHosted()
    provider.refund_status = RefundStatus.PENDING
    p, order = await paid_order(sessions, provider)
    msg = refund(order)
    first = await p.process(REFUND, msg)
    assert first.outcome == Outcome.ACK and not first.duplicate
    pay = await stored(sessions, order)
    assert pay.status == PaymentStatus.REFUNDING and pay.refund_ref == "re_1"
    assert await subjects(sessions) == ["action_required", "succeeded"]
    assert (await p.process(REFUND, msg)).duplicate and (await p.process(REFUND, refund(order))).duplicate
    assert provider.refunds == ["pi_1"], "one refund, whoever asks again"

    # Its webhook twenty times, as one event and as others about the same refund.
    ids = ["evt_a"] * 10 + [f"evt_b{i}" for i in range(10)]
    moved = await asyncio.gather(*(p.follow_event(refund_said(RefundStatus.SUCCEEDED, i)) for i in ids))
    assert moved.count(True) == 1
    assert (await stored(sessions, order)).status == PaymentStatus.REFUNDED
    assert await subjects(sessions) == ["action_required", "succeeded", "refunded"]
    assert not await p.follow_event(refund_said(RefundStatus.PENDING, "evt_late")), "an old webhook moves nothing back"
    assert (await stored(sessions, order)).status == PaymentStatus.REFUNDED


async def test_a_webhook_that_beats_our_own_write(sessions: async_sessionmaker[AsyncSession]) -> None:
    class Fast(FakeHosted):
        async def refund(self, *, idempotency_key: str, charge_ref: str, amount_cents: int) -> Refund:
            made = await super().refund(
                idempotency_key=idempotency_key, charge_ref=charge_ref, amount_cents=amount_cents
            )
            assert await p.follow_event(refund_said(RefundStatus.SUCCEEDED, "evt_fast"))
            return made

    provider = Fast()
    provider.refund_status = RefundStatus.PENDING  # what the provider said first arrives last
    p, order = await paid_order(sessions, provider)
    assert (await p.process(REFUND, refund(order))).outcome == Outcome.ACK
    assert (await stored(sessions, order)).status == PaymentStatus.REFUNDED
    assert (await subjects(sessions)).count("refunded") == 1


async def test_a_refund_the_provider_could_not_take_is_sent_again(sessions: async_sessionmaker[AsyncSession]) -> None:
    provider = FakeHosted()
    p, order = await paid_order(sessions, provider)
    msg = refund(order)
    provider.down = True
    assert (await p.process(REFUND, msg)).outcome == Outcome.RETRY
    pay = await stored(sessions, order)
    assert pay.status == PaymentStatus.REFUNDING and pay.refund_ref is None
    provider.down = False
    again = await p.process(REFUND, msg, attempt=2)
    assert again.outcome == Outcome.ACK and not again.duplicate
    assert (await stored(sessions, order)).status == PaymentStatus.REFUNDED and len(provider.refunds) == 2


@pytest.mark.parametrize("first", [RefundStatus.SUCCEEDED, RefundStatus.PENDING, RefundStatus.FAILED])
async def test_a_refund_that_fails_is_made_again_by_a_person(
    sessions: async_sessionmaker[AsyncSession], first: RefundStatus
) -> None:
    provider = FakeHosted()
    provider.refund_status = first
    p, order = await paid_order(sessions, provider)
    with capture_logs() as logs:
        await p.process(REFUND, refund(order))
        await p.follow_event(refund_said(RefundStatus.FAILED, "evt_failed"))
    assert (await stored(sessions, order)).status == PaymentStatus.REFUND_FAILED
    assert [e["event"] for e in logs if e["log_level"] == "error"] == ["refund failed: a person must make it again"]
    assert (await p.process(REFUND, refund(order))).duplicate and len(provider.refunds) == 1, "we do not try again"
    assert not await p.follow_event(refund_said(RefundStatus.SUCCEEDED, "evt_old")), "the failed one stays failed"

    # From the provider's dashboard: another refund of the same payment, which waits first.
    assert await p.follow_event(refund_said(RefundStatus.PENDING, "evt_2a", "re_2"))
    assert (await stored(sessions, order)).status == PaymentStatus.REFUNDING
    assert not await p.follow_event(refund_said(RefundStatus.FAILED, "evt_again")), "the first one's, once more"
    assert await p.follow_event(refund_said(RefundStatus.SUCCEEDED, "evt_2b", "re_2"))
    pay = await stored(sessions, order)
    assert pay.status == PaymentStatus.REFUNDED and pay.refund_ref == "re_2"
    told = await subjects(sessions)
    assert told.count("refunded") == (2 if first == RefundStatus.SUCCEEDED else 1)
    assert told.count("refund_failed") == 1


async def test_a_refund_webhook_that_does_not_fit_changes_nothing(sessions: async_sessionmaker[AsyncSession]) -> None:
    provider = FakeHosted()
    p, order = await paid_order(sessions, provider)
    assert not await p.follow_event(refund_said(RefundStatus.SUCCEEDED, "evt_0")), "no order asked for it"
    assert (await stored(sessions, order)).status == PaymentStatus.SUCCEEDED
    provider.refund_status = RefundStatus.PENDING
    await p.process(REFUND, refund(order))
    before = await count(sessions, InboxMessage)
    for wrong in ({"payment_ref": "pi_other"}, {"amount_cents": 1}, {"currency": "EUR"}, {"ref": "re_other"}):
        with pytest.raises(WebhookMismatchError):
            await p.follow_event(refund_said(RefundStatus.SUCCEEDED, "evt_refund", **wrong))
    assert await count(sessions, InboxMessage) == before, "it must be read again when it comes back"
    assert (await stored(sessions, order)).status == PaymentStatus.REFUNDING
    assert await p.follow_event(refund_said(RefundStatus.SUCCEEDED, "evt_refund")), "the same event id, now right"


async def test_a_waiting_refund_is_asked_about_after_a_minute_then_hourly(
    sessions: async_sessionmaker[AsyncSession],
) -> None:
    provider = FakeHosted()
    provider.refund_status = RefundStatus.PENDING
    p, order = await paid_order(sessions, provider)
    await p.process(REFUND, refund(order))
    asked = [await checker(sessions, p, provider, in_s=s).run_once() for s in (55, 61, 600, 3600, 3662)]
    assert asked == [0, 1, 0, 0, 1] and provider.read == ["re_1", "re_1"]
    provider.refund_status = RefundStatus.SUCCEEDED
    assert await checker(sessions, p, provider, in_s=8000).run_once() == 1
    assert (await stored(sessions, order)).status == PaymentStatus.REFUNDED
    assert (await subjects(sessions)).count("refunded") == 1
    assert await checker(sessions, p, provider, in_s=90_000).run_once() == 0, "it has ended: nobody asks again"


async def test_each_refused_card_is_told_once_and_the_payment_goes_on(
    sessions: async_sessionmaker[AsyncSession],
) -> None:
    provider, order = FakeHosted(), uuid.uuid4()
    p = hosted_processor(sessions, provider)
    await p.process(PLACED, placed(order, None, checkout=CHECKOUT))

    def refused(event_id: str) -> RefusedEvent:
        return RefusedEvent(event_id, "payment_intent.payment_failed", payment_id_for(order))

    # Three cards, the first one's webhook twenty times.
    ids = ["evt_no1"] * 20 + ["evt_no2", "evt_no3"]
    told = await asyncio.gather(*(p.refuse(refused(i)) for i in ids))
    assert told.count(True) == 3
    assert (await stored(sessions, order)).status == PaymentStatus.PENDING
    assert await p.settle(paid_session(order))
    assert await p.refuse(refused("evt_no4")), "one that arrives after the money still counts"
    assert (await stored(sessions, order)).status == PaymentStatus.SUCCEEDED
    assert sorted(await subjects(sessions)) == ["action_required", *["attempt_refused"] * 4, "succeeded"]

    before = await count(sessions, InboxMessage)
    with pytest.raises(WebhookMismatchError):
        await p.refuse(RefusedEvent("evt_no5", "payment_intent.payment_failed", uuid.uuid4()))
    assert await count(sessions, InboxMessage) == before, "it must be read again when it comes back"
