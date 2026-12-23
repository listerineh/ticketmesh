"""Order placement and the outbox relay against a real Postgres.

Needs ORDERS_TEST_DATABASE_URL (postgresql+asyncpg://...). CI sets it and
fails the job if these tests skip."""

import asyncio
import os
import uuid
from datetime import UTC, datetime, timedelta

import pytest
from sqlalchemy import func, select
from sqlalchemy.exc import IntegrityError
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker
from ticketmesh.inventory.v1 import inventory_pb2

from orders.catalog import EventSnapshot
from orders.errors import (
    AmountTooSmallError,
    DependencyUnavailableError,
    HoldNotActiveError,
    HoldNotFoundError,
    IdempotencyKeyReusedError,
    OrderInProgressError,
    PaymentRequiredError,
    PriceChangedError,
    SeatsUnavailableError,
)
from orders.events import Checkout
from orders.inventory import HeldSeats, HeldZone, HoldView
from orders.models import Order, OrderStatus, OutboxMessage
from orders.outbox import Relay
from orders.promotions import Discount, Terms
from orders.service import REJECTED_SEATS, OrderService, PlaceOrder, PlaceOrderFromHold

URL = os.environ.get("ORDERS_TEST_DATABASE_URL")
pytestmark = pytest.mark.skipif(not URL, reason="ORDERS_TEST_DATABASE_URL not set")

EVENT = uuid.UUID("7c9e6679-7425-40de-944b-e07fc1f90ae7")


class FakeInventory:
    """Behaves like inventory: idempotent on idempotency_key."""

    def __init__(self) -> None:
        self.mode = "ok"
        self.calls: list[str] = []
        self.holds: dict[str, uuid.UUID] = {}
        self.delays: list[float] = []  # per-call latency, in call order; default 10 ms
        self.called = asyncio.Event()
        # Holds the buyer placed earlier, by id: what GetHold answers (C5).
        self.existing: dict[uuid.UUID, tuple[str, HoldView]] = {}
        # ConfirmHold answers (a free order, C18): False when the hold lapsed.
        self.confirms = True
        self.confirmed: list[uuid.UUID] = []

    async def confirm_hold(self, *, hold_id: uuid.UUID, buyer_id: str) -> bool:
        self.confirmed.append(hold_id)
        return self.confirms

    async def hold_seats(
        self, *, event_id: uuid.UUID, buyer_id: str, seat_ids: list[str], idempotency_key: str
    ) -> HeldSeats:
        self.calls.append(idempotency_key)
        self.called.set()
        await asyncio.sleep(self.delays.pop(0) if self.delays else 0.01)  # let concurrent callers interleave
        if self.mode == "down":
            raise DependencyUnavailableError("inventory: UNAVAILABLE")
        if self.mode == "taken":
            raise SeatsUnavailableError([seat_ids[-1]])
        hold_id = self.holds.setdefault(idempotency_key, uuid.uuid4())
        return HeldSeats(
            hold_id=hold_id,
            seat_ids=seat_ids,
            total_cents=5000 * len(seat_ids),
            currency="USD",
            expires_at=datetime.now(UTC) + timedelta(minutes=10),
            replayed=len(self.calls) > 1,
        )

    async def get_hold(self, *, hold_id: uuid.UUID, buyer_id: str) -> HoldView | None:
        self.calls.append(f"get-{hold_id}")
        await asyncio.sleep(0.01)
        if self.mode == "down":
            raise DependencyUnavailableError("inventory: UNAVAILABLE")
        found = self.existing.get(hold_id)
        return found[1] if found and found[0] == buyer_id else None

    def add_hold(
        self,
        *,
        buyer_id: str = "buyer-1",
        status: int = inventory_pb2.HOLD_STATUS_HELD,
        seat_ids: tuple[str, ...] = ("main-A-1", "main-A-2"),
        zones: tuple[HeldZone, ...] = (),
    ) -> HoldView:
        hold = HoldView(
            hold_id=uuid.uuid4(),
            event_id=EVENT,
            seat_ids=list(seat_ids),
            total_cents=5000 * len(seat_ids) + sum(z.price_cents * z.quantity for z in zones),
            currency="USD",
            expires_at=datetime.now(UTC) + timedelta(minutes=8),
            status=status,
            zones=zones,
            seat_prices=tuple(5000 for _ in seat_ids),
        )
        self.existing[hold.hold_id] = (buyer_id, hold)
        return hold


def req(key: str = "checkout-0001", seats: list[str] | None = None) -> PlaceOrder:
    return PlaceOrder(
        buyer_id="buyer-1", idempotency_key=key, event_id=EVENT, seat_ids=seats or ["main-A-1", "main-A-2"]
    )


async def count(sessions: async_sessionmaker[AsyncSession], model: type[Order] | type[OutboxMessage]) -> int:
    async with sessions() as s:
        return int((await s.execute(select(func.count()).select_from(model))).scalar_one())


async def test_place_then_replay(sessions: async_sessionmaker[AsyncSession]) -> None:
    inv = FakeInventory()
    svc = OrderService(sessions, inv)
    first = await svc.place(req())
    assert first.created and first.order.status == OrderStatus.AWAITING_PAYMENT
    assert first.order.total_cents == 10000 and first.order.currency == "USD"
    assert inv.calls == [f"order-{first.order.id}"]

    again = await svc.place(req())
    assert not again.created and again.order.id == first.order.id
    assert len(inv.calls) == 1, "a finished order must not call inventory again"
    assert await count(sessions, Order) == 1
    assert await count(sessions, OutboxMessage) == 1

    async with sessions() as s:
        msg = (await s.execute(select(OutboxMessage))).scalar_one()
    assert msg.subject == "orders.order.placed" and msg.payload["data"]["orderId"] == str(first.order.id)


async def test_fifty_concurrent_identical_requests_make_one_order(sessions: async_sessionmaker[AsyncSession]) -> None:
    inv = FakeInventory()
    svc = OrderService(sessions, inv)
    results = await asyncio.gather(*(svc.place(req("double-click-1")) for _ in range(50)))

    ids = {r.order.id for r in results}
    assert len(ids) == 1, f"50 identical requests produced {len(ids)} orders"
    assert sum(r.created for r in results) == 1
    assert {r.order.status for r in results} == {OrderStatus.AWAITING_PAYMENT}
    assert await count(sessions, Order) == 1
    assert await count(sessions, OutboxMessage) == 1, "the event must be emitted exactly once"
    # Every inventory call, however many raced, used the same derived key.
    assert set(inv.calls) == {f"order-{ids.pop()}"}


async def test_the_creator_reports_created_even_when_a_retry_finishes_first(
    sessions: async_sessionmaker[AsyncSession],
) -> None:
    # A inserts the order and calls inventory slowly; B (same key) arrives
    # later, gets a fast inventory answer and moves the order out of pending.
    inv = FakeInventory()
    inv.delays = [0.2, 0.0]
    svc = OrderService(sessions, inv)
    a = asyncio.create_task(svc.place(req("race-key-1")))
    await inv.called.wait()  # A has claimed the order and is inside inventory
    b = await svc.place(req("race-key-1"))
    assert b.order.status == OrderStatus.AWAITING_PAYMENT and not b.created

    first = await a
    assert first.order.id == b.order.id
    assert first.created, "the request that inserted the order is the one that created it (201)"
    assert await count(sessions, OutboxMessage) == 1


async def test_same_key_different_request_is_rejected(sessions: async_sessionmaker[AsyncSession]) -> None:
    svc = OrderService(sessions, FakeInventory())
    await svc.place(req("reused-key-1"))
    with pytest.raises(IdempotencyKeyReusedError):
        await svc.place(req("reused-key-1", seats=["main-B-9"]))


async def test_same_key_with_another_payment_token_is_another_request(
    sessions: async_sessionmaker[AsyncSession],
) -> None:
    svc = OrderService(sessions, FakeInventory())
    first = PlaceOrder(
        buyer_id="buyer-1", idempotency_key="token-key-1", event_id=EVENT, seat_ids=["main-A-1"], payment_token="tok_ok"
    )
    await svc.place(first)
    with pytest.raises(IdempotencyKeyReusedError):
        await svc.place(PlaceOrder(**{**first.__dict__, "payment_token": "tok_declined"}))
    async with sessions() as s:
        stored = (await s.execute(select(Order))).scalar_one()
    assert stored.payment_token == "tok_ok"


async def test_unavailable_seats_reject_the_order_once(sessions: async_sessionmaker[AsyncSession]) -> None:
    inv = FakeInventory()
    inv.mode = "taken"
    svc = OrderService(sessions, inv)
    placed = await svc.place(req("taken-1"))
    assert placed.order.status == OrderStatus.REJECTED
    assert placed.order.rejection_reason == REJECTED_SEATS and placed.order.unavailable_seats == ["main-A-2"]

    inv.mode = "ok"  # even if seats free up, the same key returns the same rejection
    again = await svc.place(req("taken-1"))
    assert again.order.id == placed.order.id and again.order.status == OrderStatus.REJECTED
    assert len(inv.calls) == 1
    assert await count(sessions, OutboxMessage) == 0


async def test_retry_after_inventory_outage_resumes_the_same_order(sessions: async_sessionmaker[AsyncSession]) -> None:
    inv = FakeInventory()
    inv.mode = "down"
    svc = OrderService(sessions, inv)
    with pytest.raises(DependencyUnavailableError):
        await svc.place(req("outage-1"))
    async with sessions() as s:
        pending = (await s.execute(select(Order))).scalar_one()
    assert pending.status == OrderStatus.PENDING

    inv.mode = "ok"
    resumed = await svc.place(req("outage-1"))
    assert resumed.order.id == pending.id and resumed.order.status == OrderStatus.AWAITING_PAYMENT
    assert inv.calls == [f"order-{pending.id}"] * 2, "the retry must reuse the same hold key"
    assert await count(sessions, Order) == 1


class FakePublisher:
    def __init__(self, fail: bool = False) -> None:
        self.fail = fail
        self.sent: list[str] = []

    async def publish(self, subject: str, payload: bytes, *, msg_id: str, headers: dict[str, str]) -> None:
        await asyncio.sleep(0.001)
        if self.fail:
            raise ConnectionError("nats down")
        self.sent.append(msg_id)


async def seed_outbox(sessions: async_sessionmaker[AsyncSession], n: int) -> None:
    async with sessions.begin() as s:
        for _ in range(n):
            s.add(OutboxMessage(id=uuid.uuid4(), subject="orders.order.placed", payload={"x": 1}))


async def test_two_relays_publish_each_message_once(sessions: async_sessionmaker[AsyncSession]) -> None:
    await seed_outbox(sessions, 40)
    pub = FakePublisher()
    a, b = Relay(sessions, pub, batch_size=7), Relay(sessions, pub, batch_size=7)
    while sum(await asyncio.gather(a.run_once(), b.run_once())):
        pass
    assert len(pub.sent) == 40 and len(set(pub.sent)) == 40
    async with sessions() as s:
        left = (await s.execute(select(func.count()).where(OutboxMessage.published_at.is_(None)))).scalar_one()
    assert left == 0


async def test_failed_publish_leaves_the_row_for_retry(sessions: async_sessionmaker[AsyncSession]) -> None:
    await seed_outbox(sessions, 1)
    with pytest.raises(ConnectionError):
        await Relay(sessions, FakePublisher(fail=True)).run_once()
    pub = FakePublisher()
    assert await Relay(sessions, pub).run_once() == 1
    assert len(pub.sent) == 1


# ── C5: an order from the buyer's own hold ──────────────────────────────────────────────


def from_hold(hold: HoldView, key: str = "pay-0001", card: str = "tok_ok") -> PlaceOrderFromHold:
    return PlaceOrderFromHold(buyer_id="buyer-1", idempotency_key=key, hold_id=hold.hold_id, payment_token=card)


async def test_an_order_from_a_hold_takes_it_without_holding_again(sessions: async_sessionmaker[AsyncSession]) -> None:
    inv = FakeInventory()
    hold = inv.add_hold()
    svc = OrderService(sessions, inv)
    placed = await svc.place_from_hold(from_hold(hold))
    assert placed.created
    o = placed.order
    assert (o.status, o.hold_id, o.event_id, o.seat_ids) == (
        OrderStatus.AWAITING_PAYMENT,
        hold.hold_id,
        EVENT,
        ["main-A-1", "main-A-2"],
    )
    assert (o.total_cents, o.currency, o.hold_expires_at, o.payment_token) == (
        10000,
        "USD",
        hold.expires_at,
        "tok_ok",
    )
    assert o.from_hold
    assert inv.calls == [f"get-{hold.hold_id}"], "no new hold: the buyer already has one"
    async with sessions() as s:
        msg = (await s.execute(select(OutboxMessage))).scalar_one()
    assert msg.subject == "orders.order.placed" and msg.payload["data"]["holdId"] == str(hold.hold_id)


class FakeCatalog:
    def __init__(self, snap: EventSnapshot | None) -> None:
        self.snap = snap
        self.asked: list[uuid.UUID] = []

    async def snapshot(self, event_id: uuid.UUID) -> EventSnapshot | None:
        self.asked.append(event_id)
        return self.snap


SNAP = EventSnapshot("Sample band live", datetime(2027, 3, 6, 20, 30, tzinfo=UTC), "Teatro Sucre", "Quito")
SNAP_JSON = {
    "name": "Sample band live",
    "startsAt": "2027-03-06T20:30:00Z",
    "venue": {"name": "Teatro Sucre", "city": "Quito"},
}


async def test_an_order_keeps_its_event_as_it_was(sessions: async_sessionmaker[AsyncSession]) -> None:
    """b5a: both ways of placing an order store catalog's snapshot, so an event
    unpublished later is still named; without an answer the order is placed anyway."""
    inv = FakeInventory()
    cat = FakeCatalog(SNAP)
    svc = OrderService(sessions, inv, catalog=cat)
    from_a_hold = (await svc.place_from_hold(from_hold(inv.add_hold()))).order
    for_seats = (await svc.place(req("seats-0001"))).order
    assert cat.asked == [EVENT, EVENT]
    async with sessions() as s:
        stored = [(await s.get(Order, o.id)) for o in (from_a_hold, for_seats)]
    assert [o.event for o in stored if o] == [SNAP_JSON, SNAP_JSON]

    silent = OrderService(sessions, inv, catalog=FakeCatalog(None))
    placed = await silent.place_from_hold(from_hold(inv.add_hold(), key="pay-0002"))
    assert placed.created and placed.order.status == OrderStatus.AWAITING_PAYMENT
    assert placed.order.event is None


async def test_an_order_of_places_only_copies_them(sessions: async_sessionmaker[AsyncSession]) -> None:
    inv = FakeInventory()
    hold = inv.add_hold(seat_ids=(), zones=(HeldZone("pista", 3, 1500),))
    placed = await OrderService(sessions, inv).place_from_hold(from_hold(hold))
    o = placed.order
    assert o.seat_ids == [] and o.total_cents == 4500
    assert o.zones == [{"zoneId": "pista", "quantity": 3, "priceCents": 1500}]
    async with sessions() as s:
        msg = (await s.execute(select(OutboxMessage))).scalar_one()
    assert msg.payload["data"]["seatIds"] == [] and msg.payload["data"]["zones"] == o.zones


async def test_an_order_from_a_hold_replays_its_key(sessions: async_sessionmaker[AsyncSession]) -> None:
    inv = FakeInventory()
    hold = inv.add_hold()
    svc = OrderService(sessions, inv)
    first = await svc.place_from_hold(from_hold(hold))
    again = await svc.place_from_hold(from_hold(hold))
    assert not again.created and again.order.id == first.order.id
    with pytest.raises(IdempotencyKeyReusedError):
        await svc.place_from_hold(from_hold(hold, card="tok_declined"))
    assert await count(sessions, Order) == 1 and await count(sessions, OutboxMessage) == 1


async def test_a_replay_answers_even_after_the_hold_moved_on(sessions: async_sessionmaker[AsyncSession]) -> None:
    inv = FakeInventory()
    hold = inv.add_hold()
    svc = OrderService(sessions, inv)
    first = await svc.place_from_hold(from_hold(hold))
    inv.existing.clear()  # paid and confirmed, or lapsed: GetHold no longer says "held"
    again = await svc.place_from_hold(from_hold(hold))
    assert again.order.id == first.order.id


@pytest.mark.parametrize(
    ("owner", "status", "error", "expired"),
    [
        ("buyer-2", inventory_pb2.HOLD_STATUS_HELD, HoldNotFoundError, None),
        ("buyer-1", inventory_pb2.HOLD_STATUS_EXPIRED, HoldNotActiveError, True),
        ("buyer-1", inventory_pb2.HOLD_STATUS_RELEASED, HoldNotActiveError, False),
        ("buyer-1", inventory_pb2.HOLD_STATUS_CONFIRMED, HoldNotActiveError, False),
    ],
)
async def test_only_the_buyers_own_held_hold_makes_an_order(
    sessions: async_sessionmaker[AsyncSession], owner: str, status: int, error: type[Exception], expired: bool | None
) -> None:
    inv = FakeInventory()
    hold = inv.add_hold(buyer_id=owner, status=status)
    with pytest.raises(error) as exc:
        await OrderService(sessions, inv).place_from_hold(from_hold(hold))
    if expired is not None:
        assert exc.value.expired is expired  # type: ignore[attr-defined]
    assert await count(sessions, Order) == 0 and await count(sessions, OutboxMessage) == 0


async def test_twenty_cards_at_once_on_one_hold_make_one_order(sessions: async_sessionmaker[AsyncSession]) -> None:
    inv = FakeInventory()
    hold = inv.add_hold()
    svc = OrderService(sessions, inv)
    results = await asyncio.gather(
        *(svc.place_from_hold(from_hold(hold, key=f"pay-race-{i:02}")) for i in range(20)), return_exceptions=True
    )
    placed = [r for r in results if not isinstance(r, BaseException)]
    refused = [r for r in results if isinstance(r, BaseException)]
    assert len(placed) == 1, f"one hold made {len(placed)} orders"
    assert all(isinstance(r, OrderInProgressError) for r in refused), refused
    assert await count(sessions, Order) == 1 and await count(sessions, OutboxMessage) == 1


async def test_after_a_declined_card_another_card_may_pay_the_same_hold(
    sessions: async_sessionmaker[AsyncSession],
) -> None:
    inv = FakeInventory()
    hold = inv.add_hold()
    svc = OrderService(sessions, inv)
    declined = await svc.place_from_hold(from_hold(hold, key="pay-first-01", card="tok_declined"))
    with pytest.raises(OrderInProgressError):
        await svc.place_from_hold(from_hold(hold, key="pay-second-1"))
    async with sessions.begin() as s:
        o = await s.get(Order, declined.order.id)
        assert o is not None
        o.status, o.cancellation_reason = OrderStatus.CANCELLED, "declined"
    second = await svc.place_from_hold(from_hold(hold, key="pay-second-1"))
    assert second.created and second.order.status == OrderStatus.AWAITING_PAYMENT


# ── C18: an order's price with a referral code ──────────────────────────────────────────


PCT20 = Discount("percent", percent=20)


class FakePromotions:
    """Behaves like promotions: one reservation per order, against a cap."""

    def __init__(self, discount: Discount | None = PCT20, cap: int | None = None) -> None:
        self.discount = discount
        self.cap = cap
        self.reserved: dict[uuid.UUID, int] = {}
        self.released: list[uuid.UUID] = []

    def _terms(self, code: str, tickets: int) -> Terms | None:
        if code != "RADIO-K7Q":
            return None
        full = self.cap is not None and sum(self.reserved.values()) + tickets > self.cap
        return Terms(code, "Radio K", None if full else self.discount, cap_reached=full)

    async def quote(self, *, code: str, event_id: uuid.UUID, tickets: int) -> Terms | None:
        return self._terms(code, tickets)

    async def redeem(self, *, order_id: uuid.UUID, code: str, event_id: uuid.UUID, tickets: int) -> Terms | None:
        terms = self._terms(code, tickets)
        if terms is not None and terms.discount is not None:
            self.reserved[order_id] = tickets
        return terms

    async def release(self, *, order_id: uuid.UUID) -> None:
        self.released.append(order_id)
        self.reserved.pop(order_id, None)


def with_code(hold: HoldView, key: str = "pay-code-01", **kw: object) -> PlaceOrderFromHold:
    args: dict[str, object] = {"payment_token": "tok_ok", "referral_code": "RADIO-K7Q", **kw}
    return PlaceOrderFromHold("buyer-1", key, hold.hold_id, **args)  # type: ignore[arg-type]


async def test_a_quote_reserves_nothing(sessions: async_sessionmaker[AsyncSession]) -> None:
    inv, promo = FakeInventory(), FakePromotions()
    hold = inv.add_hold()
    p = await OrderService(sessions, inv, promotions=promo).quote("buyer-1", hold.hold_id, "RADIO-K7Q")
    assert (p.subtotal_cents, p.discount_cents, p.total_cents) == (10000, 2000, 8000)
    assert promo.reserved == {} and await count(sessions, Order) == 0
    with pytest.raises(HoldNotFoundError):
        await OrderService(sessions, inv, promotions=promo).quote("someone-else", hold.hold_id, None)


async def test_an_order_with_a_code_freezes_its_price_and_reserves(sessions: async_sessionmaker[AsyncSession]) -> None:
    inv, promo = FakeInventory(), FakePromotions()
    hold = inv.add_hold()
    placed = await OrderService(sessions, inv, promotions=promo).place_from_hold(
        with_code(hold, expected_total_cents=8000)
    )
    o = placed.order
    assert (o.subtotal_cents, o.discount_cents, o.total_cents) == (10000, 2000, 8000)
    assert (o.referral_code, o.referral_label, o.status) == ("RADIO-K7Q", "Radio K", OrderStatus.AWAITING_PAYMENT)
    assert promo.reserved == {o.id: 2}
    async with sessions() as s:
        msg = (await s.execute(select(OutboxMessage))).scalar_one()
    assert msg.subject == "orders.order.placed" and msg.payload["data"]["totalCents"] == 8000


async def test_a_code_that_does_not_apply_is_ignored(sessions: async_sessionmaker[AsyncSession]) -> None:
    inv = FakeInventory()
    hold = inv.add_hold()
    placed = await OrderService(sessions, inv, promotions=FakePromotions()).place_from_hold(
        with_code(hold, referral_code="NOPE-0000")
    )
    o = placed.order
    assert (o.subtotal_cents, o.discount_cents, o.total_cents, o.referral_code) == (10000, 0, 10000, None)


async def test_a_reached_cap_keeps_the_code_without_a_discount(sessions: async_sessionmaker[AsyncSession]) -> None:
    inv, promo = FakeInventory(), FakePromotions(cap=1)
    hold = inv.add_hold()
    placed = await OrderService(sessions, inv, promotions=promo).place_from_hold(with_code(hold))
    assert (placed.order.discount_cents, placed.order.referral_code) == (0, "RADIO-K7Q")
    assert promo.reserved == {}


async def test_another_price_is_refused_and_gives_the_reservation_back(
    sessions: async_sessionmaker[AsyncSession],
) -> None:
    inv, promo = FakeInventory(), FakePromotions()
    hold = inv.add_hold()
    with pytest.raises(PriceChangedError) as caught:
        await OrderService(sessions, inv, promotions=promo).place_from_hold(with_code(hold, expected_total_cents=10000))
    assert caught.value.price.as_json()["totalCents"] == 8000  # type: ignore[attr-defined]
    assert promo.reserved == {} and len(promo.released) == 1 and await count(sessions, Order) == 0


async def test_an_order_above_0_needs_a_token(sessions: async_sessionmaker[AsyncSession]) -> None:
    inv, promo = FakeInventory(), FakePromotions()
    hold = inv.add_hold()
    with pytest.raises(PaymentRequiredError):
        await OrderService(sessions, inv, promotions=promo).place_from_hold(with_code(hold, payment_token=None))
    assert promo.reserved == {} and await count(sessions, Order) == 0


async def test_a_free_order_is_paid_at_once_without_payments(sessions: async_sessionmaker[AsyncSession]) -> None:
    inv, promo = FakeInventory(), FakePromotions(Discount("percent", percent=100))
    hold = inv.add_hold()
    svc = OrderService(sessions, inv, promotions=promo)
    placed = await svc.place_from_hold(with_code(hold, payment_token=None, expected_total_cents=0))
    o = placed.order
    assert placed.created and (o.status, o.total_cents, o.payment_id) == (OrderStatus.PAID, 0, None)
    assert inv.confirmed == [hold.hold_id]
    async with sessions() as s:
        msgs = list((await s.execute(select(OutboxMessage))).scalars())
    assert [m.subject for m in msgs] == ["orders.order.paid"], "no placed event: payments has nothing to charge"
    assert "paymentId" not in msgs[0].payload["data"]
    assert msgs[0].payload["data"]["referral"] == {"code": "RADIO-K7Q", "discountCents": 10000, "tickets": 2}
    again = await svc.place_from_hold(with_code(hold, payment_token=None, expected_total_cents=0))
    assert not again.created and again.order.id == o.id and inv.confirmed == [hold.hold_id]


async def test_a_free_order_on_a_lapsed_hold_expires(sessions: async_sessionmaker[AsyncSession]) -> None:
    inv, promo = FakeInventory(), FakePromotions(Discount("fixed", amount_cents=5000))
    inv.confirms = False
    hold = inv.add_hold()
    placed = await OrderService(sessions, inv, promotions=promo).place_from_hold(with_code(hold, payment_token=None))
    assert placed.order.status == OrderStatus.EXPIRED
    async with sessions() as s:
        msg = (await s.execute(select(OutboxMessage))).scalar_one()
    assert msg.subject == "orders.order.expired", "promotions gives the code's tickets back on it"


async def test_a_free_order_left_pending_is_finished_by_its_replay(sessions: async_sessionmaker[AsyncSession]) -> None:
    inv, promo = FakeInventory(), FakePromotions(Discount("percent", percent=100))
    hold = inv.add_hold()
    svc = OrderService(sessions, inv, promotions=promo)
    placed = await svc.place_from_hold(with_code(hold, payment_token=None))
    async with sessions.begin() as s:  # as if the process died before confirming
        o = await s.get(Order, placed.order.id)
        assert o is not None
        o.status = OrderStatus.PENDING
    again = await svc.place_from_hold(with_code(hold, payment_token=None))
    assert again.order.status == OrderStatus.PAID and len(inv.confirmed) == 2


async def test_only_a_free_order_is_paid_without_a_payment(sessions: async_sessionmaker[AsyncSession]) -> None:
    inv = FakeInventory()
    hold = inv.add_hold()
    placed = await OrderService(sessions, inv).place_from_hold(from_hold(hold))
    with pytest.raises(IntegrityError, match="orders_paid_has_payment"):
        async with sessions.begin() as s:
            o = await s.get(Order, placed.order.id)
            assert o is not None
            o.status = OrderStatus.PAID  # 100.00 paid with no payment


# ── C27: an order paid on the provider's page ───────────────────────────────────────────

CHECKOUT = Checkout("http://localhost:5173/es/orders/{orderId}", "es")


async def test_a_checkout_waits_without_a_token(sessions: async_sessionmaker[AsyncSession]) -> None:
    inv = FakeInventory()
    hold = inv.add_hold()
    svc = OrderService(sessions, inv, catalog=FakeCatalog(SNAP))
    req = PlaceOrderFromHold("buyer-1", "pay-page-01", hold.hold_id, checkout=CHECKOUT)
    placed = await svc.place_from_hold(req)
    assert placed.created and placed.order.status == OrderStatus.AWAITING_PAYMENT
    assert placed.order.payment_token is None and placed.order.payment_url is None
    async with sessions() as s:
        data = (await s.execute(select(OutboxMessage))).scalar_one().payload["data"]
    assert data["checkout"] == {"returnUrl": CHECKOUT.return_url, "locale": "es"}
    assert data["eventName"] == "Sample band live" and "paymentToken" not in data

    assert (await svc.place_from_hold(req)).order.id == placed.order.id, "the same key replays"
    with pytest.raises(OrderInProgressError) as e:
        await svc.place_from_hold(PlaceOrderFromHold("buyer-1", "pay-page-02", hold.hold_id, checkout=CHECKOUT))
    assert e.value.order_id == placed.order.id
    with pytest.raises(IdempotencyKeyReusedError):
        await svc.place_from_hold(from_hold(hold, key="pay-page-01"))


@pytest.mark.parametrize(("off", "refused"), [(4999, True), (4976, True), (4975, False), (5000, False)])
async def test_the_providers_floor(sessions: async_sessionmaker[AsyncSession], off: int, refused: bool) -> None:
    # Off each of two tickets at 5000: totals of 2, 48, 50 and 0 cents.
    inv, promo = FakeInventory(), FakePromotions(Discount("fixed", amount_cents=off))
    svc = OrderService(sessions, inv, promotions=promo)
    req = with_code(inv.add_hold(), payment_token=None, checkout=CHECKOUT)
    if refused:
        with pytest.raises(AmountTooSmallError):
            await svc.place_from_hold(req)
        assert promo.reserved == {} and await count(sessions, Order) == 0
    else:
        placed = await svc.place_from_hold(req)
        assert placed.order.total_cents == 2 * (5000 - off)
        free = placed.order.total_cents == 0
        assert placed.order.status == (OrderStatus.PAID if free else OrderStatus.AWAITING_PAYMENT)
