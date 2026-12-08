"""GET /v1/orders (C6): the buyer's orders, newest first, by cursor. Service faked."""

import uuid
from datetime import UTC, datetime, timedelta

import httpx
import pytest
from fastapi import FastAPI

from orders import cursor as cursors
from orders.api import install_error_handlers, router
from orders.errors import InvalidCursorError
from orders.models import Order, OrderStatus
from orders.service import OrderPage

T0 = datetime(2027, 1, 1, tzinfo=UTC)


def order(minutes: int) -> Order:
    return Order(
        id=uuid.uuid4(),
        buyer_id="buyer-1",
        idempotency_key=f"k-{minutes:04d}",
        request_hash="h",
        event_id=uuid.uuid4(),
        seat_ids=["main-A-1"],
        status=OrderStatus.PAID,
        created_at=T0 + timedelta(minutes=minutes),
    )


class FakeList:
    def __init__(self, page: OrderPage) -> None:
        self.page = page
        self.got: tuple[str, int, tuple[datetime, uuid.UUID] | None] | None = None

    async def list_for_buyer(self, buyer_id: str, limit: int, after: tuple[datetime, uuid.UUID] | None) -> OrderPage:
        self.got = (buyer_id, limit, after)
        return self.page


def client(svc: FakeList) -> httpx.AsyncClient:
    app = FastAPI()
    install_error_handlers(app)
    app.include_router(router(lambda: svc))  # type: ignore[arg-type, return-value]
    return httpx.AsyncClient(transport=httpx.ASGITransport(app=app), base_url="http://orders")


ME = {"X-User-Id": "buyer-1"}


async def test_a_page_of_orders_with_a_cursor_to_the_next() -> None:
    newer, older = order(2), order(1)
    svc = FakeList(OrderPage([newer, older], (older.created_at, older.id)))
    async with client(svc) as c:
        r = await c.get("/v1/orders", headers=ME)
    assert r.status_code == 200, r.text
    body = r.json()
    assert [o["orderId"] for o in body["items"]] == [str(newer.id), str(older.id)]
    assert body["items"][0]["status"] == "paid" and "createdAt" in body["items"][0]
    assert cursors.decode(body["nextCursor"]) == (older.created_at, older.id)
    assert svc.got == ("buyer-1", 20, None), "default limit 20, the caller's own orders"


async def test_the_cursor_reaches_the_service_and_the_last_page_says_so() -> None:
    last = order(1)
    svc = FakeList(OrderPage([last], None))
    after = (T0 + timedelta(minutes=5), uuid.uuid4())
    async with client(svc) as c:
        r = await c.get("/v1/orders", params={"limit": 1, "cursor": cursors.encode(*after)}, headers=ME)
    assert r.status_code == 200 and r.json()["nextCursor"] is None
    assert svc.got == ("buyer-1", 1, after)


async def test_no_orders_is_an_empty_page() -> None:
    async with client(FakeList(OrderPage([], None))) as c:
        r = await c.get("/v1/orders", headers=ME)
    assert r.json() == {"items": [], "nextCursor": None}


@pytest.mark.parametrize("limit", ["0", "51", "-1", "ten"])
async def test_a_limit_outside_1_to_50_is_invalid(limit: str) -> None:
    async with client(FakeList(OrderPage([], None))) as c:
        r = await c.get("/v1/orders", params={"limit": limit}, headers=ME)
    assert r.status_code == 400 and r.json()["error"]["code"] == "validation_failed"


@pytest.mark.parametrize(
    "cursor",
    [
        "not base64 !",
        "bm90IGpzb24",  # "not json"
        cursors.encode(T0, uuid.uuid4())[:-3],  # cut short
        "WyIyMDI3LTAxLTAxVDAwOjAwOjAwIiwieCJd",  # ["2027-01-01T00:00:00","x"]: naive time, bad id
        "x" * 300,
    ],
)
async def test_a_tampered_cursor_is_invalid(cursor: str) -> None:
    svc = FakeList(OrderPage([], None))
    async with client(svc) as c:
        r = await c.get("/v1/orders", params={"cursor": cursor}, headers=ME)
    assert r.status_code == 400 and r.json()["error"]["code"] == "invalid_cursor"
    assert svc.got is None


async def test_without_the_sidecar_identity_it_is_401() -> None:
    async with client(FakeList(OrderPage([], None))) as c:
        r = await c.get("/v1/orders")
    assert r.status_code == 401


def test_a_cursor_round_trips_to_the_microsecond() -> None:
    at, oid = datetime(2027, 3, 4, 5, 6, 7, 891011, tzinfo=UTC), uuid.uuid4()
    assert cursors.decode(cursors.encode(at, oid)) == (at, oid)
    with pytest.raises(InvalidCursorError):
        cursors.decode("")
