"""orders' promotions client (C18): one call with a deadline; whatever goes
wrong, the order is priced without the code."""

import json
import uuid
from typing import Any

import httpx

from orders.promotions import Discount, HttpPromotions, NoPromotions, Terms

EVENT = uuid.UUID("7c9e6679-7425-40de-944b-e07fc1f90ae7")
ORDER = uuid.UUID("0b8f5c1e-2f4a-4d7e-9c3b-6a1d2e3f4a5b")


class Tokens:
    async def get(self) -> str:
        return "svc-token"


def promotions(handler: Any) -> tuple[HttpPromotions, list[httpx.Request]]:
    seen: list[httpx.Request] = []

    def record(req: httpx.Request) -> httpx.Response:
        seen.append(req)
        return handler(req)  # type: ignore[no-any-return]

    http = httpx.AsyncClient(transport=httpx.MockTransport(record))
    return HttpPromotions(http, Tokens(), "http://promotions:4000/", 0.5), seen  # type: ignore[arg-type]


TERMS = {
    "code": "RADIO-K7Q",
    "label": "Radio K",
    "discount": {"kind": "percent", "percent": 20},
    "capReached": False,
}


async def test_a_quote_asks_with_a_service_token() -> None:
    p, seen = promotions(lambda _: httpx.Response(200, json=TERMS))
    terms = await p.quote(code="RADIO-K7Q", event_id=EVENT, tickets=2)
    assert terms == Terms("RADIO-K7Q", "Radio K", Discount("percent", percent=20))
    req = seen[0]
    assert str(req.url) == "http://promotions:4000/internal/referrals/RADIO-K7Q/quote"
    assert req.headers["authorization"] == "Bearer svc-token"
    assert json.loads(req.content) == {"eventId": str(EVENT), "tickets": 2}


async def test_a_redemption_names_the_order() -> None:
    fixed = {**TERMS, "discount": {"kind": "fixed", "amountCents": 500}}
    p, seen = promotions(lambda _: httpx.Response(200, json=fixed))
    terms = await p.redeem(order_id=ORDER, code="RADIO-K7Q", event_id=EVENT, tickets=3)
    assert terms is not None and terms.discount == Discount("fixed", amount_cents=500)
    assert seen[0].url.path == "/internal/referrals/RADIO-K7Q/redemptions"
    assert json.loads(seen[0].content) == {"orderId": str(ORDER), "eventId": str(EVENT), "tickets": 3}


async def test_a_plain_code_and_a_reached_cap() -> None:
    p, _ = promotions(lambda _: httpx.Response(200, json={**TERMS, "discount": None, "capReached": True}))
    assert await p.quote(code="RADIO-K7Q", event_id=EVENT, tickets=2) == Terms(
        "RADIO-K7Q", "Radio K", None, cap_reached=True
    )


async def test_a_code_that_does_not_apply_is_none() -> None:
    p, _ = promotions(lambda _: httpx.Response(404, json={"error": {"code": "not_found"}}))
    assert await p.quote(code="NOPE-0000", event_id=EVENT, tickets=1) is None


async def test_a_failing_quote_prices_without_the_code() -> None:
    def down(_: httpx.Request) -> httpx.Response:
        raise httpx.ReadTimeout("slow")

    for handler in (down, lambda _: httpx.Response(500), lambda _: httpx.Response(200, json={"x": 1})):
        p, _ = promotions(handler)
        assert await p.quote(code="RADIO-K7Q", event_id=EVENT, tickets=1) is None


async def test_a_redemption_without_an_answer_is_released() -> None:
    def handler(req: httpx.Request) -> httpx.Response:
        if req.url.path.endswith("/redemptions"):
            raise httpx.ReadTimeout("it may have reserved")
        return httpx.Response(204)

    p, seen = promotions(handler)
    assert await p.redeem(order_id=ORDER, code="RADIO-K7Q", event_id=EVENT, tickets=1) is None
    assert [r.url.path for r in seen] == [
        "/internal/referrals/RADIO-K7Q/redemptions",
        f"/internal/referrals/redemptions/{ORDER}/release",
    ]


async def test_a_failed_release_is_only_logged() -> None:
    p, _ = promotions(lambda _: httpx.Response(503))
    await p.release(order_id=ORDER)  # no raise


async def test_no_promotions_ignores_every_code() -> None:
    none = NoPromotions()
    assert await none.quote(code="RADIO-K7Q", event_id=EVENT, tickets=1) is None
    assert await none.redeem(order_id=ORDER, code="RADIO-K7Q", event_id=EVENT, tickets=1) is None
