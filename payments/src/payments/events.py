"""Events payments consumes and emits. Shapes mirror contracts/events/; the
contract tests check both directions against those schemas.

Consumers are tolerant readers: unknown fields are ignored, so a producer can
add optional fields without breaking us. What we do read is validated
strictly; a message that fails is poison, retrying cannot fix it."""

import uuid
from datetime import UTC, datetime
from typing import Annotated, Any, Literal

from pydantic import AwareDatetime, BaseModel, ConfigDict, Field

from payments.models import Payment

ORDER_PLACED_SUBJECT = "orders.order.placed"
ORDER_EXPIRED_SUBJECT = "orders.order.expired"
REFUND_REQUESTED_SUBJECT = "orders.refund.requested"

SUCCEEDED_SUBJECT = "payments.payment.succeeded"
FAILED_SUBJECT = "payments.payment.failed"
REFUNDED_SUBJECT = "payments.payment.refunded"
REFUND_FAILED_SUBJECT = "payments.payment.refund_failed"
ATTEMPT_REFUSED_SUBJECT = "payments.payment.attempt_refused"
ACTION_REQUIRED_SUBJECT = "payments.payment.action_required"

Currency = Annotated[str, Field(pattern=r"^[A-Z]{3}$")]
# A web address with the order's id in its path, and no query or fragment.
RETURN_URL = r"^https?://[A-Za-z0-9.-]+(:[0-9]{1,5})?/[^\s{}?#]*\{orderId\}[^\s{}?#]*$"
Cents = Annotated[int, Field(ge=0, strict=True)]


class _In(BaseModel):
    model_config = ConfigDict(extra="ignore", frozen=True, populate_by_name=True)


class Checkout(_In):
    """The buyer pays on the provider's page and comes back to return_url (C27)."""

    return_url: str = Field(alias="returnUrl", max_length=300, pattern=RETURN_URL)
    locale: Literal["en", "es"]


class OrderPlacedData(_In):
    order_id: uuid.UUID = Field(alias="orderId")
    buyer_id: str = Field(alias="buyerId", min_length=1)
    total_cents: Cents = Field(alias="totalCents")
    currency: Currency
    payment_token: str | None = Field(default=None, alias="paymentToken")
    hold_expires_at: AwareDatetime = Field(alias="holdExpiresAt")
    checkout: Checkout | None = None
    event_name: str | None = Field(default=None, alias="eventName", min_length=1)


class RefundRequestedData(_In):
    order_id: uuid.UUID = Field(alias="orderId")
    payment_id: uuid.UUID = Field(alias="paymentId")
    amount_cents: Cents = Field(alias="amountCents")
    currency: Currency
    # Not acted on: orders keeps the cause. A cause outside the contract is poison.
    reason: Literal["hold_lapsed", "event_cancelled"]


class OrderExpiredData(_In):
    order_id: uuid.UUID = Field(alias="orderId")


class OrderPlaced(_In):
    specversion: Literal["1.0"]
    id: uuid.UUID
    type: Literal["ticketmesh.orders.order.placed.v1"]
    data: OrderPlacedData


class RefundRequested(_In):
    specversion: Literal["1.0"]
    id: uuid.UUID
    type: Literal["ticketmesh.orders.refund.requested.v1"]
    data: RefundRequestedData


class OrderExpired(_In):
    specversion: Literal["1.0"]
    id: uuid.UUID
    type: Literal["ticketmesh.orders.order.expired.v1"]
    data: OrderExpiredData


def _iso(dt: datetime) -> str:
    return dt.astimezone(UTC).isoformat().replace("+00:00", "Z")


def _envelope(subject: str, payment: Payment, now: datetime, data: dict[str, Any]) -> dict[str, Any]:
    return {
        "specversion": "1.0",
        "id": str(uuid.uuid4()),
        "type": f"ticketmesh.{subject}.v1",
        "source": "/payments",
        "time": _iso(now),
        "subject": str(payment.order_id),
        "datacontenttype": "application/json",
        "data": data,
    }


def _money(payment: Payment) -> dict[str, Any]:
    return {
        "paymentId": str(payment.id),
        "orderId": str(payment.order_id),
        "amountCents": payment.amount_cents,
        "currency": payment.currency,
    }


def payment_succeeded(payment: Payment, now: datetime) -> dict[str, Any]:
    return _envelope(SUCCEEDED_SUBJECT, payment, now, _money(payment))


def payment_failed(payment: Payment, now: datetime) -> dict[str, Any]:
    assert payment.failure_reason
    return _envelope(FAILED_SUBJECT, payment, now, {**_money(payment), "reason": payment.failure_reason})


def payment_refunded(payment: Payment, now: datetime) -> dict[str, Any]:
    return _envelope(REFUNDED_SUBJECT, payment, now, _money(payment))


def payment_refund_failed(payment: Payment, now: datetime) -> dict[str, Any]:
    return _envelope(REFUND_FAILED_SUBJECT, payment, now, _money(payment))


def payment_attempt_refused(payment: Payment, now: datetime) -> dict[str, Any]:
    """One card refused on the provider's page. The payment goes on."""
    ids = {"paymentId": str(payment.id), "orderId": str(payment.order_id)}
    return _envelope(ATTEMPT_REFUSED_SUBJECT, payment, now, {**ids, "reason": "declined"})


def payment_action_required(payment: Payment, url: str, expires_at: datetime, now: datetime) -> dict[str, Any]:
    """For orders alone: whoever holds the link can pay."""
    return _envelope(
        ACTION_REQUIRED_SUBJECT,
        payment,
        now,
        {"paymentId": str(payment.id), "orderId": str(payment.order_id), "url": url, "expiresAt": _iso(expires_at)},
    )
