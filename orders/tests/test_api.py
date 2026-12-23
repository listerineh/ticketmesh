"""HTTP contract of the orders API, with the service faked (no sockets)."""

import uuid
from datetime import UTC, datetime, timedelta
from typing import Any, cast

import httpx
import pytest
from fastapi import FastAPI

from orders.api import install_error_handlers, list_item, order_json, router
from orders.errors import (
    AmountTooSmallError,
    DependencyUnavailableError,
    HoldNotActiveError,
    HoldNotFoundError,
    IdempotencyKeyReusedError,
    OrderInProgressError,
    OrderNotFoundError,
    PaymentRequiredError,
    PriceChangedError,
)
from orders.events import Checkout
from orders.inventory import HoldView
from orders.models import Order, OrderStatus
from orders.pricing import Price, price
from orders.promotions import Discount, Terms
from orders.service import REJECTED_NOT_ON_SALE, REJECTED_SEATS, Placed, PlaceOrder, PlaceOrderFromHold

EVENT = uuid.UUID("7c9e6679-7425-40de-944b-e07fc1f90ae7")
BUYER = {"X-User-Id": "buyer-1", "Idempotency-Key": "checkout-0001"}
BODY = {"eventId": str(EVENT), "seatIds": ["main-A-1", "main-A-2"]}
HOLD = uuid.UUID("0b8f5c1e-2f4a-4d7e-9c3b-6a1d2e3f4a5b")
CHECKOUT = {"returnUrl": "http://localhost:5173/es/orders/{orderId}", "locale": "es"}
FROM_HOLD = {"holdId": str(HOLD), "paymentToken": "tok_ok"}


def order(status: str = OrderStatus.AWAITING_PAYMENT, **kw: Any) -> Order:
    o = Order(
        id=uuid.uuid4(),
        buyer_id="buyer-1",
        idempotency_key="checkout-0001",
        request_hash="h",
        event_id=EVENT,
        seat_ids=["main-A-1", "main-A-2"],
        status=status,
        created_at=datetime(2027, 1, 1, tzinfo=UTC),
    )
    if status == OrderStatus.AWAITING_PAYMENT:
        o.hold_id, o.total_cents, o.currency = uuid.uuid4(), 10000, "USD"
        o.hold_expires_at = datetime(2027, 1, 1, 0, 10, tzinfo=UTC)
    for k, v in kw.items():
        setattr(o, k, v)
    return o


class FakeService:
    def __init__(self, result: Placed | Price | Exception) -> None:
        self.result = result
        self.got: PlaceOrder | None = None
        self.got_hold: PlaceOrderFromHold | None = None
        self.got_quote: tuple[str, uuid.UUID, str | None] | None = None

    async def place(self, req: PlaceOrder) -> Placed:
        self.got = req
        if isinstance(self.result, Exception):
            raise self.result
        assert isinstance(self.result, Placed)
        return self.result

    async def place_from_hold(self, req: PlaceOrderFromHold) -> Placed:
        self.got_hold = req
        if isinstance(self.result, Exception):
            raise self.result
        assert isinstance(self.result, Placed)
        return self.result

    async def quote(self, buyer_id: str, hold_id: uuid.UUID, referral_code: str | None) -> Price:
        self.got_quote = (buyer_id, hold_id, referral_code)
        if isinstance(self.result, Exception):
            raise self.result
        assert isinstance(self.result, Price)
        return self.result

    async def get_for_buyer(self, order_id: uuid.UUID, buyer_id: str) -> Order:
        if buyer_id != "buyer-1":
            raise OrderNotFoundError(str(order_id))
        assert isinstance(self.result, Placed)
        return self.result.order


def client(svc: FakeService) -> httpx.AsyncClient:
    app = FastAPI()
    install_error_handlers(app)
    app.include_router(router(lambda: svc))  # type: ignore[arg-type, return-value]
    return httpx.AsyncClient(transport=httpx.ASGITransport(app=app), base_url="http://orders")


async def test_new_order_is_201_with_location_and_camel_case() -> None:
    placed = Placed(order(), created=True)
    svc = FakeService(placed)
    async with client(svc) as c:
        r = await c.post("/v1/orders", json=BODY, headers=BUYER)
    assert r.status_code == 201, r.text
    body = r.json()
    assert (
        body["orderId"] == str(placed.order.id) and body["status"] == "awaiting_payment" and body["totalCents"] == 10000
    )
    assert r.headers["location"] == f"/v1/orders/{placed.order.id}"
    assert "idempotent-replayed" not in r.headers
    assert svc.got == PlaceOrder("buyer-1", "checkout-0001", EVENT, ["main-A-1", "main-A-2"])


async def test_payment_token_reaches_the_service() -> None:
    svc = FakeService(Placed(order(), created=True))
    async with client(svc) as c:
        r = await c.post("/v1/orders", json={**BODY, "paymentToken": "tok_declined"}, headers=BUYER)
    assert r.status_code == 201
    assert svc.got is not None and svc.got.payment_token == "tok_declined"


async def test_replay_is_200_with_header() -> None:
    async with client(FakeService(Placed(order(), created=False))) as c:
        r = await c.post("/v1/orders", json=BODY, headers=BUYER)
    assert r.status_code == 200 and r.headers["idempotent-replayed"] == "true"


@pytest.mark.parametrize(("reason", "status"), [(REJECTED_SEATS, 409), (REJECTED_NOT_ON_SALE, 404)])
async def test_rejected_orders(reason: str, status: int) -> None:
    rejected = order(OrderStatus.REJECTED, rejection_reason=reason, unavailable_seats=["main-A-2"])
    async with client(FakeService(Placed(rejected, created=True))) as c:
        r = await c.post("/v1/orders", json=BODY, headers=BUYER)
    assert r.status_code == status
    assert r.json()["status"] == "rejected" and r.json()["rejectionReason"] == reason


@pytest.mark.parametrize(
    ("headers", "body", "status", "code"),
    [
        ({"Idempotency-Key": "checkout-0001"}, BODY, 401, "unauthorized"),
        ({"X-User-Id": "b"}, BODY, 400, "idempotency_key_required"),
        ({**BUYER, "Idempotency-Key": "short"}, BODY, 400, "idempotency_key_required"),
        (BUYER, {**BODY, "seatIds": ["a", "a"]}, 400, "validation_failed"),
        (BUYER, {**BODY, "seatIds": [str(i) for i in range(11)]}, 400, "validation_failed"),
        (BUYER, {**BODY, "eventId": "not-a-uuid"}, 400, "validation_failed"),
        (BUYER, {**BODY, "price": 0}, 400, "validation_failed"),
        (BUYER, {**BODY, "paymentToken": "4111111111111111"}, 400, "validation_failed"),
    ],
)
async def test_rejects_bad_requests_with_the_envelope(
    headers: dict[str, str], body: Any, status: int, code: str
) -> None:
    async with client(FakeService(Placed(order(), created=True))) as c:
        r = await c.post("/v1/orders", json=body, headers={**headers, "X-Request-Id": "req-12345678"})
    assert r.status_code == status, r.text
    assert r.json()["error"]["code"] == code
    assert r.json()["error"]["request_id"] == "req-12345678"


@pytest.mark.parametrize(
    ("exc", "status", "code"),
    [
        (IdempotencyKeyReusedError("x"), 422, "idempotency_key_reused"),
        (DependencyUnavailableError("x"), 503, "temporarily_unavailable"),
    ],
)
async def test_service_errors(exc: Exception, status: int, code: str) -> None:
    async with client(FakeService(exc)) as c:
        r = await c.post("/v1/orders", json=BODY, headers=BUYER)
    assert r.status_code == status and r.json()["error"]["code"] == code
    if status == 503:
        assert r.headers["retry-after"] == "1"


async def test_get_is_owner_only() -> None:
    placed = Placed(order(), created=True)
    async with client(FakeService(placed)) as c:
        mine = await c.get(f"/v1/orders/{placed.order.id}", headers={"X-User-Id": "buyer-1"})
        theirs = await c.get(f"/v1/orders/{placed.order.id}", headers={"X-User-Id": "someone-else"})
    assert mine.status_code == 200
    assert theirs.status_code == 404 and theirs.json()["error"]["code"] == "not_found"


async def test_after_write_runs_only_when_an_order_awaits_payment() -> None:
    calls = 0

    async def after_write() -> None:
        nonlocal calls
        calls += 1
        raise ConnectionError("pubsub down")  # must not fail the request

    for result, expected in [
        (Placed(order(), created=True), 1),
        (Placed(order(OrderStatus.REJECTED, rejection_reason=REJECTED_SEATS), created=True), 0),
    ]:
        calls = 0
        app = FastAPI()
        install_error_handlers(app)
        svc = FakeService(result)
        app.include_router(router(cast(Any, lambda svc=svc: svc), after_write=after_write))
        async with httpx.AsyncClient(transport=httpx.ASGITransport(app=app), base_url="http://orders") as c:
            r = await c.post("/v1/orders", json=BODY, headers=BUYER)
        assert r.status_code in (201, 409)
        assert calls == expected


# ── C5: an order from the buyer's own hold ──────────────────────────────────────────────


async def test_an_order_from_a_hold_reaches_its_own_path() -> None:
    svc = FakeService(Placed(order(hold_id=HOLD), created=True))
    async with client(svc) as c:
        r = await c.post("/v1/orders", json=FROM_HOLD, headers=BUYER)
    assert r.status_code == 201, r.text
    assert r.json()["holdId"] == str(HOLD) and r.json()["zones"] == []
    assert svc.got_hold == PlaceOrderFromHold("buyer-1", "checkout-0001", HOLD, "tok_ok")
    assert svc.got is None


async def test_an_order_returns_its_places() -> None:
    zones = [{"zoneId": "pista", "quantity": 3, "priceCents": 1500}]
    svc = FakeService(Placed(order(hold_id=HOLD, seat_ids=[], zones=zones), created=True))
    async with client(svc) as c:
        r = await c.post("/v1/orders", json=FROM_HOLD, headers=BUYER)
    assert r.status_code == 201, r.text
    assert r.json()["seatIds"] == [] and r.json()["zones"] == zones


@pytest.mark.parametrize(
    "body",
    [
        {**BODY, "referralCode": "RADIO-K7Q"},  # a code goes with a hold only
        {**BODY, "expectedTotalCents": 100},
        {**FROM_HOLD, "referralCode": "radio-k7q"},
        {**FROM_HOLD, "expectedTotalCents": -1},
        {**FROM_HOLD, "seatIds": ["main-A-1"]},  # one shape or the other, never both
        {**FROM_HOLD, "eventId": str(EVENT)},
        {"paymentToken": "tok_ok"},  # neither
        {**FROM_HOLD, "checkout": CHECKOUT},  # a token or the page, never both
        {**BODY, "checkout": CHECKOUT},  # the page goes with a hold only
        {"holdId": str(HOLD), "checkout": {**CHECKOUT, "locale": "fr"}},
        {"holdId": str(HOLD), "checkout": {**CHECKOUT, "returnUrl": "http://localhost:5173/orders"}},
        {"holdId": str(HOLD), "checkout": {**CHECKOUT, "returnUrl": "javascript:alert({orderId})"}},
        {"holdId": str(HOLD), "checkout": {**CHECKOUT, "returnUrl": "http://a@localhost/{orderId}"}},
        {"holdId": str(HOLD), "checkout": {**CHECKOUT, "returnUrl": "http://localhost/{orderId}?x=1"}},
        {**FROM_HOLD, "holdId": "not-a-uuid"},
    ],
)
async def test_an_order_is_one_shape_or_the_other(body: dict[str, Any]) -> None:
    async with client(FakeService(Placed(order(), created=True))) as c:
        r = await c.post("/v1/orders", json=body, headers=BUYER)
    assert r.status_code == 400, r.text
    assert r.json()["error"]["code"] == "validation_failed"


@pytest.mark.parametrize(
    ("exc", "status", "code"),
    [
        (HoldNotFoundError("x"), 404, "hold_not_found"),
        (HoldNotActiveError(expired=True), 409, "hold_expired"),
        (HoldNotActiveError(expired=False), 409, "hold_not_active"),
        (OrderInProgressError("x", uuid.uuid4()), 409, "order_in_progress"),
        (IdempotencyKeyReusedError("x"), 422, "idempotency_key_reused"),
    ],
)
async def test_hold_errors(exc: Exception, status: int, code: str) -> None:
    async with client(FakeService(exc)) as c:
        r = await c.post("/v1/orders", json=FROM_HOLD, headers=BUYER)
    assert r.status_code == status and r.json()["error"]["code"] == code


# ── C18: an order's price with a referral code ──────────────────────────────────────────


RADIO = Terms("RADIO-K7Q", "Radio K", Discount("percent", percent=20))


def a_price(code: Terms | None = RADIO) -> Price:
    h = HoldView(
        HOLD,
        EVENT,
        ["main-A-1", "main-A-2"],
        5000,
        "USD",
        datetime(2027, 1, 1, tzinfo=UTC),
        1,
        seat_prices=(2500, 2500),
    )
    return price(h, code)


async def test_a_quote_answers_the_price_with_the_code() -> None:
    svc = FakeService(a_price())
    async with client(svc) as c:
        r = await c.post("/v1/orders/quote", json={"holdId": str(HOLD), "referralCode": "RADIO-K7Q"}, headers=BUYER)
    assert r.status_code == 200, r.text
    assert r.json() == {
        "holdId": str(HOLD),
        "subtotalCents": 5000,
        "discountCents": 1000,
        "totalCents": 4000,
        "currency": "USD",
        "referral": {"code": "RADIO-K7Q", "label": "Radio K", "capReached": False},
    }
    assert svc.got_quote == ("buyer-1", HOLD, "RADIO-K7Q")


@pytest.mark.parametrize(
    ("exc", "status", "code"),
    [
        (HoldNotFoundError("x"), 404, "hold_not_found"),
        (HoldNotActiveError(expired=True), 409, "hold_expired"),
        (DependencyUnavailableError("x"), 503, "temporarily_unavailable"),
    ],
)
async def test_quote_errors(exc: Exception, status: int, code: str) -> None:
    async with client(FakeService(exc)) as c:
        r = await c.post("/v1/orders/quote", json={"holdId": str(HOLD)}, headers=BUYER)
    assert r.status_code == status and r.json()["error"]["code"] == code


@pytest.mark.parametrize(
    "body", [{}, {"holdId": "x"}, {"holdId": str(HOLD), "referralCode": "a"}, {"holdId": str(HOLD), "x": 1}]
)
async def test_a_quote_request_is_validated(body: dict[str, Any]) -> None:
    async with client(FakeService(a_price())) as c:
        r = await c.post("/v1/orders/quote", json=body, headers=BUYER)
    assert r.status_code == 400 and r.json()["error"]["code"] == "validation_failed"


async def test_the_code_and_expected_total_reach_the_service() -> None:
    o = order(
        hold_id=HOLD, subtotal_cents=5000, discount_cents=1000, referral_code="RADIO-K7Q", referral_label="Radio K"
    )
    o.total_cents = 4000
    svc = FakeService(Placed(o, created=True))
    body = {**FROM_HOLD, "referralCode": "RADIO-K7Q", "expectedTotalCents": 4000}
    async with client(svc) as c:
        r = await c.post("/v1/orders", json=body, headers=BUYER)
    assert r.status_code == 201, r.text
    assert svc.got_hold == PlaceOrderFromHold("buyer-1", "checkout-0001", HOLD, "tok_ok", "RADIO-K7Q", 4000)
    out = r.json()
    assert (out["subtotalCents"], out["discountCents"], out["totalCents"]) == (5000, 1000, 4000)
    assert out["referral"] == {"code": "RADIO-K7Q", "label": "Radio K"}


async def test_an_order_before_slice_c_has_no_price_fields() -> None:
    async with client(FakeService(Placed(order(), created=True))) as c:
        r = await c.post("/v1/orders", json=BODY, headers=BUYER)
    assert not {"subtotalCents", "discountCents", "referral"} & r.json().keys()


async def test_a_free_order_needs_no_token_and_has_no_payment() -> None:
    o = order(OrderStatus.PAID, hold_id=HOLD, total_cents=0, currency="USD", subtotal_cents=5000, discount_cents=5000)
    svc = FakeService(Placed(o, created=True))
    async with client(svc) as c:
        r = await c.post("/v1/orders", json={"holdId": str(HOLD), "expectedTotalCents": 0}, headers=BUYER)
    assert r.status_code == 201, r.text
    assert r.json()["status"] == "paid" and r.json()["paymentId"] is None and r.json()["referral"] is None
    assert svc.got_hold is not None and svc.got_hold.payment_token is None


async def test_a_changed_price_is_409_with_the_new_quote() -> None:
    new = a_price(None)
    async with client(FakeService(PriceChangedError(new))) as c:
        r = await c.post("/v1/orders", json={**FROM_HOLD, "expectedTotalCents": 4000}, headers=BUYER)
    assert r.status_code == 409
    err = r.json()["error"]
    assert err["code"] == "price_changed" and err["details"] == new.as_json()


async def test_an_order_above_0_without_a_token_is_422() -> None:
    async with client(FakeService(PaymentRequiredError("x"))) as c:
        r = await c.post("/v1/orders", json={"holdId": str(HOLD)}, headers=BUYER)
    assert r.status_code == 422 and r.json()["error"]["code"] == "payment_required"


async def test_after_write_runs_for_a_free_order_too() -> None:
    calls = 0

    async def after_write() -> None:
        nonlocal calls
        calls += 1

    app = FastAPI()
    install_error_handlers(app)
    o = order(OrderStatus.PAID, hold_id=HOLD, total_cents=0, currency="USD")
    svc = FakeService(Placed(o, created=True))
    app.include_router(router(lambda: svc, after_write=after_write))  # type: ignore[arg-type, return-value]
    async with httpx.AsyncClient(transport=httpx.ASGITransport(app=app), base_url="http://orders") as c:
        await c.post("/v1/orders", json={"holdId": str(HOLD)}, headers=BUYER)
    assert calls == 1


# ── C27: an order paid on the provider's page ───────────────────────────────────────────

LINK = "http://localhost:8090/pay/cs_test_1"


async def test_a_checkout_reaches_the_service() -> None:
    svc = FakeService(Placed(order(hold_id=HOLD), created=True))
    async with client(svc) as c:
        r = await c.post("/v1/orders", json={"holdId": str(HOLD), "checkout": CHECKOUT}, headers=BUYER)
    assert r.status_code == 201 and r.json()["payment"] is None, "the link comes a moment later"
    assert svc.got_hold is not None and svc.got_hold.payment_token is None
    assert svc.got_hold.checkout == Checkout(CHECKOUT["returnUrl"], "es")


def test_the_link_shows_only_while_the_order_can_be_paid() -> None:
    now = datetime.now(UTC)
    ahead, behind = now + timedelta(minutes=5), now - timedelta(seconds=1)
    waiting = order(payment_url=LINK, hold_expires_at=ahead)
    assert order_json(waiting)["payment"] == {"url": LINK, "expiresAt": order_json(waiting)["holdExpiresAt"]}
    row = list_item(waiting)
    assert row["payable"] is True and "payment" not in row and LINK not in str(row)
    for ended in (
        order(hold_expires_at=ahead),  # no page yet
        order(payment_url=LINK, hold_expires_at=behind),
        order(OrderStatus.PAID, payment_url=LINK, hold_expires_at=ahead),
        order(OrderStatus.CANCELLED, payment_url=LINK, hold_expires_at=ahead),
    ):
        assert order_json(ended)["payment"] is None and list_item(ended)["payable"] is False


async def test_an_order_in_progress_names_the_order() -> None:
    paying = uuid.uuid4()
    async with client(FakeService(OrderInProgressError("x", paying))) as c:
        r = await c.post("/v1/orders", json=FROM_HOLD, headers=BUYER)
    assert r.json()["error"]["details"] == {"orderId": str(paying)}


async def test_a_total_the_provider_cannot_charge_is_422() -> None:
    async with client(FakeService(AmountTooSmallError("x"))) as c:
        r = await c.post("/v1/orders", json={"holdId": str(HOLD), "checkout": CHECKOUT}, headers=BUYER)
    assert r.status_code == 422 and r.json()["error"]["code"] == "amount_too_small"
