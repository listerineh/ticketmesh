"""HTTP contract of the orders API, with the service faked (no sockets)."""

import uuid
from datetime import UTC, datetime
from typing import Any

import httpx
import pytest
from fastapi import FastAPI

from orders.api import install_error_handlers, router
from orders.errors import (
    DependencyUnavailableError,
    HoldNotActiveError,
    HoldNotFoundError,
    IdempotencyKeyReusedError,
    OrderInProgressError,
    OrderNotFoundError,
)
from orders.models import Order, OrderStatus
from orders.service import REJECTED_NOT_ON_SALE, REJECTED_SEATS, Placed, PlaceOrder, PlaceOrderFromHold

EVENT = uuid.UUID("7c9e6679-7425-40de-944b-e07fc1f90ae7")
BUYER = {"X-User-Id": "buyer-1", "Idempotency-Key": "checkout-0001"}
BODY = {"eventId": str(EVENT), "seatIds": ["main-A-1", "main-A-2"]}
HOLD = uuid.UUID("0b8f5c1e-2f4a-4d7e-9c3b-6a1d2e3f4a5b")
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
    def __init__(self, result: Placed | Exception) -> None:
        self.result = result
        self.got: PlaceOrder | None = None
        self.got_hold: PlaceOrderFromHold | None = None

    async def place(self, req: PlaceOrder) -> Placed:
        self.got = req
        if isinstance(self.result, Exception):
            raise self.result
        return self.result

    async def place_from_hold(self, req: PlaceOrderFromHold) -> Placed:
        self.got_hold = req
        if isinstance(self.result, Exception):
            raise self.result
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
        app.include_router(router(lambda svc=svc: svc, after_write=after_write))  # type: ignore[arg-type, return-value]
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
        {"holdId": str(HOLD)},  # from a hold, the card is what the order is for
        {**FROM_HOLD, "seatIds": ["main-A-1"]},  # one shape or the other, never both
        {**FROM_HOLD, "eventId": str(EVENT)},
        {"paymentToken": "tok_ok"},  # neither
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
        (OrderInProgressError("x"), 409, "order_in_progress"),
        (IdempotencyKeyReusedError("x"), 422, "idempotency_key_reused"),
    ],
)
async def test_hold_errors(exc: Exception, status: int, code: str) -> None:
    async with client(FakeService(exc)) as c:
        r = await c.post("/v1/orders", json=FROM_HOLD, headers=BUYER)
    assert r.status_code == status and r.json()["error"]["code"] == code
