"""Producer side of the HTTP contract TicketStudio reads (contracts/http, slice g): every answer
orders gives on the routes TicketStudio calls validates against the committed schema. The service
is faked with orders filled the way the database fills them; the Go e2e checks the real answers."""

import json
import uuid
from datetime import UTC, datetime, timedelta
from functools import cache
from pathlib import Path
from typing import Any

import httpx
from fastapi import FastAPI
from jsonschema import Draft202012Validator, FormatChecker

from orders.api import install_error_handlers, router
from orders.errors import (
    AmountTooSmallError,
    HoldNotFoundError,
    IdempotencyKeyReusedError,
    OrderInProgressError,
    OrderNotFoundError,
    PaymentRequiredError,
    PriceChangedError,
)
from orders.inventory import HeldZone, HoldView
from orders.models import Order, OrderStatus
from orders.pricing import Price, price
from orders.promotions import Discount, Terms
from orders.service import REJECTED_SEATS, EventRefunds, OrderPage, Placed, PlaceOrder, PlaceOrderFromHold

CONTRACTS = Path(__file__).resolve().parents[2] / "contracts" / "http"
EVENT = uuid.UUID("7c9e6679-7425-40de-944b-e07fc1f90ae7")
T0 = datetime(2027, 1, 1, tzinfo=UTC)
BUYER = {"X-User-Id": "buyer-1", "Idempotency-Key": "checkout-0001"}


@cache
def validator(name: str) -> Draft202012Validator:
    schema = json.loads((CONTRACTS / f"{name}.v1.schema.json").read_text())
    return Draft202012Validator(schema, format_checker=FormatChecker())


def expect_contract(name: str, body: Any) -> None:
    errors = [f"{list(e.absolute_path)}: {e.message}" for e in validator(name).iter_errors(body)]
    assert not errors, f"{name}: {errors}\n{body}"


def order(status: str, **kw: Any) -> Order:
    o = Order(
        id=uuid.uuid4(),
        buyer_id="buyer-1",
        idempotency_key="checkout-0001",
        request_hash="h",
        event_id=EVENT,
        seat_ids=["main-A-1"],
        zones=[{"zoneId": "pista", "quantity": 2, "priceCents": 1500}],
        status=status,
        created_at=T0,
    )
    if status != OrderStatus.REJECTED:
        o.hold_id, o.total_cents, o.currency = uuid.uuid4(), 6500, "USD"
        o.hold_expires_at = datetime(2027, 1, 1, 0, 10, tzinfo=UTC)
    for k, v in kw.items():
        setattr(o, k, v)
    return o


PAYABLE = order(
    OrderStatus.AWAITING_PAYMENT,
    payment_url="http://localhost:8090/pay/cs_test_1",
    hold_expires_at=datetime.now(UTC) + timedelta(minutes=10),
)
ORDERS = [
    order(OrderStatus.AWAITING_PAYMENT),
    # Waiting for its buyer on the provider's page (C27).
    PAYABLE,
    order(OrderStatus.PAID, payment_id=uuid.uuid4()),
    order(OrderStatus.CANCELLED, cancellation_reason="declined"),
    order(OrderStatus.REJECTED, rejection_reason=REJECTED_SEATS, unavailable_seats=["main-A-1"]),
    # Priced with a referral code (C18): discounted, and free (paid with no payment).
    order(
        OrderStatus.AWAITING_PAYMENT,
        subtotal_cents=6500,
        discount_cents=1300,
        total_cents=5200,
        referral_code="RADIO-K7Q",
        referral_label="Radio K",
    ),
    order(
        OrderStatus.PAID,
        subtotal_cents=6500,
        discount_cents=6500,
        total_cents=0,
        referral_code="RADIO-K7Q",
        referral_label="Radio K",
    ),
    order(OrderStatus.PAID, payment_id=uuid.uuid4(), subtotal_cents=6500, discount_cents=0),
    # Refunds, under way and done, with why (C25).
    order(OrderStatus.REFUNDING, payment_id=uuid.uuid4(), refund_cause="hold_lapsed"),
    order(OrderStatus.REFUNDED, payment_id=uuid.uuid4(), refund_cause="event_cancelled", refund_message="Ill."),
    order(OrderStatus.REFUNDED, total_cents=0, refund_cause="event_cancelled", refund_message="Ill."),
    # With its event as it was at placement (b5a).
    order(
        OrderStatus.PAID,
        payment_id=uuid.uuid4(),
        event={"name": "Sample band", "startsAt": "2027-03-06T20:30:00Z", "venue": {"name": "Hall", "city": "Cuenca"}},
    ),
]

HOLD = HoldView(
    uuid.uuid4(),
    EVENT,
    ["main-A-1"],
    6500,
    "USD",
    T0,
    1,
    zones=(HeldZone("pista", 2, 1500),),
    seat_prices=(3500,),
)
QUOTES = [
    price(HOLD, None),
    price(HOLD, Terms("RADIO-K7Q", "Radio K", Discount("percent", percent=20))),
    price(HOLD, Terms("RADIO-K7Q", "Radio K", None, cap_reached=True)),
    price(HOLD, Terms("FREE-0001", "Free", Discount("fixed", amount_cents=10000))),
]


class FakeService:
    def __init__(self, result: Order | Exception, quote: Price = QUOTES[0]) -> None:
        self.result = result
        self.price = quote

    async def quote(self, buyer_id: str, hold_id: uuid.UUID, referral_code: str | None) -> Price:
        if isinstance(self.result, Exception):
            raise self.result
        return self.price

    def _answer(self) -> Placed:
        if isinstance(self.result, Exception):
            raise self.result
        return Placed(self.result, created=True)

    async def place(self, req: PlaceOrder) -> Placed:
        return self._answer()

    async def place_from_hold(self, req: PlaceOrderFromHold) -> Placed:
        return self._answer()

    async def get_for_buyer(self, order_id: uuid.UUID, buyer_id: str) -> Order:
        return self._answer().order

    async def event_refunds(self, event_id: uuid.UUID) -> EventRefunds:
        return EventRefunds(3, 1, 2)

    async def list_for_buyer(self, buyer_id: str, limit: int, after: tuple[datetime, uuid.UUID] | None) -> OrderPage:
        return OrderPage(items=ORDERS, after=(T0, ORDERS[-1].id))


def client(svc: FakeService) -> httpx.AsyncClient:
    app = FastAPI()
    install_error_handlers(app)
    app.include_router(router(lambda: svc))  # type: ignore[arg-type, return-value]
    return httpx.AsyncClient(transport=httpx.ASGITransport(app=app), base_url="http://orders")


async def test_orders_answers_keep_the_contract() -> None:
    hold_body = {"holdId": str(uuid.uuid4()), "paymentToken": "tok_ok"}
    seats_body = {"eventId": str(EVENT), "seatIds": ["main-A-1"]}
    for o in ORDERS:
        async with client(FakeService(o)) as c:
            for body in (hold_body, seats_body):
                r = await c.post("/v1/orders", json=body, headers=BUYER)
                expect_contract("orders.order", r.json())
            expect_contract("orders.order", (await c.get(f"/v1/orders/{o.id}", headers=BUYER)).json())
    async with client(FakeService(ORDERS[0])) as c:
        page = await c.get("/v1/orders?limit=4", headers=BUYER)
    assert page.status_code == 200, page.text
    expect_contract("orders.order-page", page.json())
    assert page.json()["nextCursor"]
    assert [o["payable"] for o in page.json()["items"]] == [o is PAYABLE for o in ORDERS]
    assert "/pay/" not in page.text, "the list never carries the link"


async def test_errors_keep_the_contract() -> None:
    hold_body = {"holdId": str(uuid.uuid4()), "paymentToken": "tok_ok"}
    for svc, method, path, body, headers in [
        (FakeService(ORDERS[0]), "POST", "/v1/orders", hold_body, {"Idempotency-Key": "checkout-0001"}),
        (FakeService(ORDERS[0]), "POST", "/v1/orders", {"holdId": "x"}, BUYER),
        (FakeService(HoldNotFoundError("h")), "POST", "/v1/orders", hold_body, BUYER),
        (FakeService(IdempotencyKeyReusedError()), "POST", "/v1/orders", hold_body, BUYER),
        (FakeService(AmountTooSmallError()), "POST", "/v1/orders", hold_body, BUYER),
        (FakeService(OrderNotFoundError("o")), "GET", f"/v1/orders/{uuid.uuid4()}", None, BUYER),
        (FakeService(ORDERS[0]), "GET", "/v1/orders?limit=99", None, BUYER),
    ]:
        async with client(svc) as c:
            r = await c.request(method, path, json=body, headers=headers)
        assert r.status_code >= 400, r.text
        expect_contract("error", r.json())


async def test_refund_counts_keep_the_contract_and_are_for_admins() -> None:
    path = f"/v1/admin/events/{EVENT}/refunds"
    async with client(FakeService(ORDERS[0])) as c:
        r = await c.get(path, headers={"X-User-Id": "a", "X-User-Roles": "buyer,admin"})
        assert r.status_code == 200 and r.json() == {"orders": 3, "refunded": 1, "inProgress": 2}
        expect_contract("admin.event-refunds", r.json())
        for url, headers, status, code in [
            (path, {}, 401, "unauthorized"),
            (path, {"X-User-Id": "a"}, 403, "insufficient_role"),
            (path, {"X-User-Id": "a", "X-User-Roles": "business"}, 403, "insufficient_role"),
            ("/v1/admin/events/x/refunds", {"X-User-Id": "a", "X-User-Roles": "admin"}, 400, "validation_failed"),
        ]:
            r = await c.get(url, headers=headers)
            assert (r.status_code, r.json()["error"]["code"]) == (status, code)
            expect_contract("error", r.json())


async def test_quotes_keep_the_contract() -> None:
    body = {"holdId": str(HOLD.hold_id), "referralCode": "RADIO-K7Q"}
    expect_contract("orders.quote-request", body)
    for q in QUOTES:
        async with client(FakeService(ORDERS[0], q)) as c:
            r = await c.post("/v1/orders/quote", json=body, headers=BUYER)
        assert r.status_code == 200, r.text
        expect_contract("orders.quote", r.json())
    assert QUOTES[3].total_cents == 0


async def test_order_requests_with_a_code_keep_the_contract() -> None:
    for body in (
        {
            "holdId": str(HOLD.hold_id),
            "paymentToken": "tok_ok",
            "referralCode": "RADIO-K7Q",
            "expectedTotalCents": 5200,
        },
        {"holdId": str(HOLD.hold_id), "expectedTotalCents": 0},
    ):
        expect_contract("orders.order-from-hold", body)
        async with client(FakeService(ORDERS[0])) as c:
            assert (await c.post("/v1/orders", json=body, headers=BUYER)).status_code == 201


async def test_price_errors_keep_the_contract() -> None:
    body = {"holdId": str(HOLD.hold_id), "expectedTotalCents": 5200}
    for q in QUOTES:
        async with client(FakeService(PriceChangedError(q))) as c:
            r = await c.post("/v1/orders", json=body, headers=BUYER)
        assert r.status_code == 409
        expect_contract("error", r.json())
        expect_contract("error.price-changed", r.json()["error"]["details"])
    async with client(FakeService(PaymentRequiredError("x"))) as c:
        r = await c.post("/v1/orders", json={"holdId": str(HOLD.hold_id)}, headers=BUYER)
    assert r.status_code == 422 and r.json()["error"]["code"] == "payment_required"
    expect_contract("error", r.json())


async def test_an_order_paid_on_the_providers_page_keeps_the_contract() -> None:
    checkout = {"returnUrl": "http://localhost:5173/es/orders/{orderId}", "locale": "es"}
    body = {"holdId": str(HOLD.hold_id), "checkout": checkout}
    expect_contract("orders.order-from-hold", body)
    async with client(FakeService(ORDERS[0])) as c:
        assert (await c.post("/v1/orders", json=body, headers=BUYER)).status_code == 201
    async with client(FakeService(OrderInProgressError("h", ORDERS[0].id))) as c:
        r = await c.post("/v1/orders", json=body, headers=BUYER)
    assert r.status_code == 409
    expect_contract("error", r.json())
    expect_contract("error.order-in-progress", r.json()["error"]["details"])
