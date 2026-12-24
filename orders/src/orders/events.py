"""Integration events orders emits. Shapes mirror contracts/events/; the
contract test validates what we build against those schemas."""

import uuid
from dataclasses import dataclass
from datetime import UTC, datetime
from typing import Annotated, Any, Literal

from pydantic import AwareDatetime, BaseModel, ConfigDict, Field

from orders.models import Order

ORDER_PLACED_SUBJECT = "orders.order.placed"
ORDER_PLACED_TYPE = "ticketmesh.orders.order.placed.v1"


def _iso(dt: datetime) -> str:
    return dt.astimezone(UTC).isoformat().replace("+00:00", "Z")


@dataclass(frozen=True)
class Checkout:
    """The buyer pays on the provider's page and comes back to return_url (C27)."""

    return_url: str  # with {orderId} where the id goes; payments checks its origin
    locale: str


def order_placed(
    order: Order, now: datetime, event_id: uuid.UUID | None = None, checkout: Checkout | None = None
) -> dict[str, Any]:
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
    if order.zones:
        data["zones"] = list(order.zones)  # optional field, added in v1 compatibly
    if order.payment_token:
        data["paymentToken"] = order.payment_token  # optional field, added in v1 compatibly
    if checkout:
        data["checkout"] = {"returnUrl": checkout.return_url, "locale": checkout.locale}  # the same, phase 17
        if order.event and order.event.get("name"):
            data["eventName"] = order.event["name"]  # what the page says is being bought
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


# --- payments -> orders ------------------------------------------------------
# Tolerant readers: unknown fields are ignored; what we read is strict. A
# message that fails parsing is poison (retrying cannot fix it).

PAYMENT_ACTION_REQUIRED_SUBJECT = "payments.payment.action_required"
PAYMENT_SUCCEEDED_SUBJECT = "payments.payment.succeeded"
PAYMENT_FAILED_SUBJECT = "payments.payment.failed"
PAYMENT_REFUNDED_SUBJECT = "payments.payment.refunded"
# For reporting. orders-payments listens to payments.payment.> and lets them pass.
NOT_FOR_ORDERS = {"payments.payment.refund_failed", "payments.payment.attempt_refused"}
REFUND_REQUESTED_SUBJECT = "orders.refund.requested"
REFUND_REQUESTED_TYPE = "ticketmesh.orders.refund.requested.v1"

Currency = Annotated[str, Field(pattern=r"^[A-Z]{3}$")]
Cents = Annotated[int, Field(ge=0, strict=True)]


class _In(BaseModel):
    # An error is logged: it names the field, never the value, which may be a payment link.
    model_config = ConfigDict(extra="ignore", frozen=True, populate_by_name=True, hide_input_in_errors=True)


class PaymentData(_In):
    payment_id: uuid.UUID = Field(alias="paymentId")
    order_id: uuid.UUID = Field(alias="orderId")
    amount_cents: Cents = Field(alias="amountCents")
    currency: Currency


class PaymentFailedData(PaymentData):
    reason: Literal["declined", "invalid_token"]


class PaymentPageData(_In):
    payment_id: uuid.UUID = Field(alias="paymentId")
    order_id: uuid.UUID = Field(alias="orderId")
    url: str = Field(pattern=r"^https?://", repr=False)


class PaymentActionRequired(_In):
    specversion: Literal["1.0"]
    id: uuid.UUID
    type: Literal["ticketmesh.payments.payment.action_required.v1"]
    data: PaymentPageData


class PaymentSucceeded(_In):
    specversion: Literal["1.0"]
    id: uuid.UUID
    type: Literal["ticketmesh.payments.payment.succeeded.v1"]
    data: PaymentData


class PaymentFailed(_In):
    specversion: Literal["1.0"]
    id: uuid.UUID
    type: Literal["ticketmesh.payments.payment.failed.v1"]
    data: PaymentFailedData


class PaymentRefunded(_In):
    specversion: Literal["1.0"]
    id: uuid.UUID
    type: Literal["ticketmesh.payments.payment.refunded.v1"]
    data: PaymentData


# --- catalog -> orders -------------------------------------------------------

EVENT_CANCELLED_SUBJECT = "catalog.event.cancelled"


class EventCancelledData(_In):
    event_id: uuid.UUID = Field(alias="eventId")
    reason: str = Field(min_length=1, max_length=500)


class EventCancelled(_In):
    specversion: Literal["1.0"]
    id: uuid.UUID
    type: Literal["ticketmesh.catalog.event.cancelled.v1"]
    time: AwareDatetime
    data: EventCancelledData


def refund_requested(order: Order, payment_id: uuid.UUID, now: datetime) -> dict[str, Any]:
    """The seats were lost after the money was taken, or the event was cancelled:
    ask payments to give it back."""
    assert order.refund_cause and order.total_cents is not None and order.currency
    return {
        "specversion": "1.0",
        "id": str(uuid.uuid4()),
        "type": REFUND_REQUESTED_TYPE,
        "source": "/orders",
        "time": _iso(now),
        "subject": str(order.id),
        "datacontenttype": "application/json",
        "data": {
            "orderId": str(order.id),
            "paymentId": str(payment_id),
            "amountCents": order.total_cents,
            "currency": order.currency,
            "reason": order.refund_cause,
        },
    }


# --- order outcomes -> notifier ---------------------------------------------

OUTCOME_SUBJECTS = {
    "paid": "orders.order.paid",
    "cancelled": "orders.order.cancelled",
    "expired": "orders.order.expired",
    "refunded": "orders.order.refunded",
}


def order_outcome(order: Order, now: datetime) -> tuple[str, dict[str, Any]]:
    """(subject, envelope) for an order that reached a final state the buyer
    should hear about: paid, cancelled, expired or refunded."""
    kind = str(order.status)
    subject = OUTCOME_SUBJECTS[kind]
    assert order.total_cents is not None and order.currency
    data: dict[str, Any] = {
        "orderId": str(order.id),
        "buyerId": order.buyer_id,
        "eventId": str(order.event_id),
        "seatIds": list(order.seat_ids),
        "totalCents": order.total_cents,
        "currency": order.currency,
    }
    if order.zones:
        data["zones"] = list(order.zones)  # optional field, added in v1 compatibly
    if kind in ("paid", "refunded") and order.payment_id:
        # A free order (total 0, C18) is paid with no payment, so no id.
        data["paymentId"] = str(order.payment_id)
    if kind == "paid" and order.referral_code:
        # The code that brought the order, discounted or not: slice d counts it.
        data["referral"] = {
            "code": order.referral_code,
            "discountCents": order.discount_cents or 0,
            "tickets": len(order.seat_ids) + sum(int(z["quantity"]) for z in order.zones or []),
        }
    if kind == "refunded":
        data["refund"] = {"cause": order.refund_cause, "message": order.refund_message}  # why (C25)
    if kind == "cancelled":
        assert order.cancellation_reason
        data["reason"] = order.cancellation_reason
    return subject, {
        "specversion": "1.0",
        "id": str(uuid.uuid4()),
        "type": f"ticketmesh.{subject}.v1",
        "source": "/orders",
        "time": _iso(now),
        "subject": str(order.id),
        "datacontenttype": "application/json",
        "data": data,
    }
