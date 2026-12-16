"""An order's price with a referral code (C18, decision 5). The table is
TicketStudio's (src/mocks/orders.spec.ts), so the mock and orders agree."""

import uuid
from datetime import UTC, datetime

import pytest

from orders.inventory import HeldZone, HoldView
from orders.pricing import discount_on, price, ticket_prices, tickets_in
from orders.promotions import Discount, Terms

PCT20 = Discount("percent", percent=20)


@pytest.mark.parametrize(
    ("prices", "discount", "expected"),
    [
        ([2500, 2500], PCT20, 1000),  # 20% of 50.00
        ([33], Discount("percent", percent=15), 5),  # 15% of 0.33 rounds half up
        ([30], Discount("percent", percent=15), 5),  # exactly 0.045, half up to 0.05
        ([29], Discount("percent", percent=15), 4),  # rounds down
        ([2500, 1000], Discount("percent", percent=100), 3500),  # the whole order
        ([2500, 2500], Discount("fixed", amount_cents=500), 1000),  # 5.00 off each of two
        ([2500, 300], Discount("fixed", amount_cents=500), 800),  # never below 0
        ([2500], None, 0),
    ],
)
def test_the_discount_on_an_order(prices: list[int], discount: Discount | None, expected: int) -> None:
    assert discount_on(prices, discount) == expected


def hold(seats: tuple[int, ...] = (2500, 2500), zones: tuple[HeldZone, ...] = ()) -> HoldView:
    return HoldView(
        hold_id=uuid.uuid4(),
        event_id=uuid.uuid4(),
        seat_ids=[f"main-A-{i}" for i in range(len(seats))],
        total_cents=sum(seats) + sum(z.price_cents * z.quantity for z in zones),
        currency="USD",
        expires_at=datetime(2027, 1, 1, tzinfo=UTC),
        status=1,
        zones=zones,
        seat_prices=seats,
    )


def test_every_ticket_is_priced_seats_and_places() -> None:
    h = hold((2500,), (HeldZone("pista", 2, 1500),))
    assert ticket_prices(h) == [2500, 1500, 1500] and tickets_in(h) == 3
    p = price(h, Terms("RADIO-K7Q", "Radio K", Discount("fixed", amount_cents=2000)))
    assert (p.subtotal_cents, p.discount_cents, p.total_cents) == (5500, 5000, 500)


def test_the_quote_json_follows_the_contract() -> None:
    h = hold()
    assert price(h, None).as_json() == {
        "holdId": str(h.hold_id),
        "subtotalCents": 5000,
        "discountCents": 0,
        "totalCents": 5000,
        "currency": "USD",
        "referral": None,
    }
    capped = price(h, Terms("RADIO-K7Q", "Radio K", None, cap_reached=True)).as_json()
    assert capped["discountCents"] == 0
    assert capped["referral"] == {"code": "RADIO-K7Q", "label": "Radio K", "capReached": True}
    assert price(h, Terms("RADIO-K7Q", "Radio K", PCT20)).total_cents == 4000
