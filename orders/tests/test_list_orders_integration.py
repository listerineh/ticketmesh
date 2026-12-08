"""The buyer's order list (C6) against a real Postgres: keyset paging on
(created_at, id). Needs ORDERS_TEST_DATABASE_URL."""

import os
import uuid
from datetime import UTC, datetime, timedelta

import pytest
from sqlalchemy import text
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from orders.models import Order, OrderStatus
from orders.service import OrderService

URL = os.environ.get("ORDERS_TEST_DATABASE_URL")
pytestmark = pytest.mark.skipif(not URL, reason="ORDERS_TEST_DATABASE_URL not set")

T0 = datetime(2027, 1, 1, tzinfo=UTC)


async def add(sessions: async_sessionmaker[AsyncSession], buyer: str, at: datetime) -> Order:
    o = Order(
        buyer_id=buyer,
        idempotency_key=f"k-{uuid.uuid4()}",
        request_hash="h",
        event_id=uuid.uuid4(),
        seat_ids=["main-A-1"],
        status=OrderStatus.PENDING,  # needs no hold or payment columns (CHECKs)
        created_at=at,
    )
    async with sessions() as s, s.begin():
        s.add(o)
    return o


async def all_pages(svc: OrderService, buyer: str, limit: int) -> list[list[uuid.UUID]]:
    pages, after = [], None
    while True:
        page = await svc.list_for_buyer(buyer, limit, after)
        pages.append([o.id for o in page.items])
        if page.after is None:
            return pages
        after = page.after


async def test_newest_first_in_pages_and_never_another_buyers(sessions: async_sessionmaker[AsyncSession]) -> None:
    mine = [await add(sessions, "buyer-1", T0 + timedelta(minutes=m)) for m in range(5)]
    await add(sessions, "buyer-2", T0 + timedelta(minutes=10))
    svc = OrderService(sessions, None)  # type: ignore[arg-type]  # lists never call inventory
    newest = [o.id for o in reversed(mine)]
    assert await all_pages(svc, "buyer-1", 2) == [newest[:2], newest[2:4], newest[4:]]
    assert await all_pages(svc, "buyer-1", 5) == [newest], "an exact page says no more"
    assert await all_pages(svc, "nobody", 20) == [[]]


async def test_orders_at_the_same_instant_are_ordered_by_id(sessions: async_sessionmaker[AsyncSession]) -> None:
    same = [await add(sessions, "buyer-1", T0) for _ in range(5)]
    svc = OrderService(sessions, None)  # type: ignore[arg-type]
    pages = await all_pages(svc, "buyer-1", 2)
    flat = [i for p in pages for i in p]
    assert flat == sorted((o.id for o in same), reverse=True)


async def test_an_order_placed_between_pages_repeats_and_skips_nothing(
    sessions: async_sessionmaker[AsyncSession],
) -> None:
    old = [await add(sessions, "buyer-1", T0 + timedelta(minutes=m)) for m in range(4)]
    svc = OrderService(sessions, None)  # type: ignore[arg-type]
    first = await svc.list_for_buyer("buyer-1", 2, None)
    new = await add(sessions, "buyer-1", T0 + timedelta(hours=1))  # placed now, newer than all
    second = await svc.list_for_buyer("buyer-1", 2, first.after)
    seen = [o.id for o in first.items + second.items]
    assert seen == [o.id for o in reversed(old)] and second.after is None
    assert new.id not in seen
    assert (await svc.list_for_buyer("buyer-1", 1, None)).items[0].id == new.id


async def test_the_list_walks_the_buyer_index(sessions: async_sessionmaker[AsyncSession]) -> None:
    async with sessions() as s:
        await s.execute(text("SET enable_seqscan = off"))
        plan = "\n".join(
            r[0]
            for r in await s.execute(
                text(
                    "EXPLAIN SELECT * FROM orders WHERE buyer_id = 'b'"
                    " AND (created_at, id) < (now(), gen_random_uuid()) ORDER BY created_at DESC, id DESC LIMIT 21"
                )
            )
        )
    assert "orders_buyer_newest" in plan, plan
