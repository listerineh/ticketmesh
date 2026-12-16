"""An order's price with a referral code (C18, phase 15 slice c, decision 5).

A fixed amount comes off each ticket and never below 0; a percentage comes
off the subtotal, rounded to the nearest cent, half up; the total is never
below 0. TicketStudio's mock follows the same table (its
src/mocks/orders.spec.ts), so tests/test_pricing.py copies it.
"""

import uuid
from dataclasses import dataclass
from typing import Any

from orders.inventory import HoldView
from orders.promotions import Discount, Terms


def discount_on(prices: list[int], discount: Discount | None) -> int:
    subtotal = sum(prices)
    if discount is None:
        return 0
    if discount.kind == "fixed":
        return sum(min(discount.amount_cents, p) for p in prices)
    return min(subtotal, (subtotal * discount.percent + 50) // 100)


def ticket_prices(hold: HoldView) -> list[int]:
    """Each ticket's price: the hold's seats, then each standing place."""
    return [*hold.seat_prices, *(z.price_cents for z in hold.zones for _ in range(z.quantity))]


def tickets_in(hold: HoldView) -> int:
    return len(hold.seat_ids) + sum(z.quantity for z in hold.zones)


@dataclass(frozen=True)
class Price:
    hold_id: uuid.UUID
    subtotal_cents: int
    discount_cents: int
    currency: str
    # The code that applies, discounted or not; None when none does.
    referral: Terms | None

    @property
    def total_cents(self) -> int:
        return self.subtotal_cents - self.discount_cents

    def as_json(self) -> dict[str, Any]:
        """The quote (contracts orders.quote, and error.price-changed)."""
        r = self.referral
        return {
            "holdId": str(self.hold_id),
            "subtotalCents": self.subtotal_cents,
            "discountCents": self.discount_cents,
            "totalCents": self.total_cents,
            "currency": self.currency,
            "referral": None if r is None else {"code": r.code, "label": r.label, "capReached": r.cap_reached},
        }


def price(hold: HoldView, terms: Terms | None) -> Price:
    """The subtotal is the hold's total, inventory's own sum of its prices."""
    discount = discount_on(ticket_prices(hold), terms.discount if terms else None)
    return Price(hold.hold_id, hold.total_cents, min(discount, hold.total_cents), hold.currency, terms)
