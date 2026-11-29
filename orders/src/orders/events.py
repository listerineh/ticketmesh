"""Integration events orders emits. Shapes mirror contracts/events/; the
contract test validates what we build against those schemas."""

import uuid
from datetime import UTC, datetime
from typing import Any

from orders.models import Order

ORDER_PLACED_SUBJECT = "orders.order.placed"
ORDER_PLACED_TYPE = "ticketmesh.orders.order.placed.v1"


def _iso(dt: datetime) -> str:
    return dt.astimezone(UTC).isoformat().replace("+00:00", "Z")


def order_placed(order: Order, now: datetime, event_id: uuid.UUID | None = None) -> dict[str, Any]:
    """CloudEvents envelope for an order that now awaits payment."""
    assert order.hold_id and order.total_cents is not None and order.currency and order.hold_expires_at
    data: dict[str, Any] = {
        "orderId": str(order.id),
        "buyerId": order.buyer_id,
        "eventId": str(order.event_id),
        "holdId": str(order.hold_id),
        "seatIds": list(order.seat_ids),
        "totalCents": order.total_cents,
        "currency": order.currency,
        "holdExpiresAt": _iso(order.hold_expires_at),
    }
    if order.payment_token:
        data["paymentToken"] = order.payment_token  # optional field, added in v1 compatibly
    return {
        "specversion": "1.0",
        "id": str(event_id or uuid.uuid4()),
        "type": ORDER_PLACED_TYPE,
        "source": "/orders",
        "time": _iso(now),
        "subject": str(order.id),
        "datacontenttype": "application/json",
        "data": data,
    }
