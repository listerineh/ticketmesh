"""Producer side of the HTTP contract TicketStudio reads (contracts/http, slice g): every answer
orders gives on the routes TicketStudio calls validates against the committed schema. The service
is faked with orders filled the way the database fills them; the Go e2e checks the real answers."""

import json
import uuid
from datetime import UTC, datetime
from functools import cache
from pathlib import Path
from typing import Any

import httpx
from fastapi import FastAPI
from jsonschema import Draft202012Validator, FormatChecker

from orders.api import install_error_handlers, router
from orders.errors import HoldNotFoundError, IdempotencyKeyReusedError, OrderNotFoundError
from orders.models import Order, OrderStatus
from orders.service import REJECTED_SEATS, OrderPage, Placed, PlaceOrder, PlaceOrderFromHold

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


ORDERS = [
    order(OrderStatus.AWAITING_PAYMENT),
    order(OrderStatus.PAID, payment_id=uuid.uuid4()),
    order(OrderStatus.CANCELLED, cancellation_reason="declined"),
    order(OrderStatus.REJECTED, rejection_reason=REJECTED_SEATS, unavailable_seats=["main-A-1"]),
]


class FakeService:
    def __init__(self, result: Order | Exception) -> None:
        self.result = result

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


async def test_errors_keep_the_contract() -> None:
    hold_body = {"holdId": str(uuid.uuid4()), "paymentToken": "tok_ok"}
    for svc, method, path, body, headers in [
        (FakeService(ORDERS[0]), "POST", "/v1/orders", hold_body, {"Idempotency-Key": "checkout-0001"}),
        (FakeService(ORDERS[0]), "POST", "/v1/orders", {"holdId": "x"}, BUYER),
        (FakeService(HoldNotFoundError("h")), "POST", "/v1/orders", hold_body, BUYER),
        (FakeService(IdempotencyKeyReusedError()), "POST", "/v1/orders", hold_body, BUYER),
        (FakeService(OrderNotFoundError("o")), "GET", f"/v1/orders/{uuid.uuid4()}", None, BUYER),
        (FakeService(ORDERS[0]), "GET", "/v1/orders?limit=99", None, BUYER),
    ]:
        async with client(svc) as c:
            r = await c.request(method, path, json=body, headers=headers)
        assert r.status_code >= 400, r.text
        expect_contract("error", r.json())
