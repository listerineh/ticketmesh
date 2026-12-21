"""orders' catalog client (b5a): one public read with a deadline; whatever goes
wrong, the order is placed without an event snapshot."""

import uuid
from datetime import UTC, datetime
from typing import Any

import httpx
import pytest

from orders.catalog import EventSnapshot, HttpCatalog, NoCatalog

EVENT = uuid.UUID("7c9e6679-7425-40de-944b-e07fc1f90ae7")

# C1's event, trimmed to what matters here plus a field the snapshot ignores.
BODY = {
    "id": str(EVENT),
    "name": "Sample band live",
    "startsAt": "2027-03-06T20:30:00Z",
    "venue": {"name": "Teatro Sucre", "city": "Quito", "coordinates": {"lat": -0.22, "lng": -78.51}},
    "seatMap": {"sections": []},
}


def catalog(handler: Any) -> tuple[HttpCatalog, list[httpx.Request]]:
    seen: list[httpx.Request] = []

    def record(req: httpx.Request) -> httpx.Response:
        seen.append(req)
        return handler(req)  # type: ignore[no-any-return]

    http = httpx.AsyncClient(transport=httpx.MockTransport(record))
    return HttpCatalog(http, "http://catalog:4000/", 0.5), seen


async def test_the_public_read_gives_the_snapshot() -> None:
    c, seen = catalog(lambda _: httpx.Response(200, json=BODY))
    snap = await c.snapshot(EVENT)
    assert snap == EventSnapshot("Sample band live", datetime(2027, 3, 6, 20, 30, tzinfo=UTC), "Teatro Sucre", "Quito")
    assert snap.as_json() == {
        "name": "Sample band live",
        "startsAt": "2027-03-06T20:30:00Z",
        "venue": {"name": "Teatro Sucre", "city": "Quito"},
    }
    assert str(seen[0].url) == f"http://catalog:4000/v1/events/{EVENT}"
    # A public read: no token goes to catalog.
    assert "authorization" not in seen[0].headers


def _timeout(req: httpx.Request) -> httpx.Response:
    raise httpx.ReadTimeout("slow", request=req)


@pytest.mark.parametrize(
    "handler",
    [
        lambda _: httpx.Response(404, json={"error": {"code": "not_found"}}),
        lambda _: httpx.Response(503),
        lambda _: httpx.Response(200, json={"name": "no venue"}),
        lambda _: httpx.Response(200, json={**BODY, "name": ""}),
        lambda _: httpx.Response(200, json={**BODY, "startsAt": "2027-03-06T20:30:00"}),
        lambda _: httpx.Response(200, text="not json"),
        _timeout,
    ],
    ids=["unpublished", "down", "no-venue", "blank-name", "no-offset", "not-json", "slow"],
)
async def test_anything_wrong_is_no_snapshot(handler: Any) -> None:
    c, _ = catalog(handler)
    assert await c.snapshot(EVENT) is None


async def test_without_catalog_there_is_none() -> None:
    assert await NoCatalog().snapshot(EVENT) is None
