"""Events payments consumes and emits. Shapes mirror contracts/events/; the
contract tests check both directions against those schemas.

Consumers are tolerant readers: unknown fields are ignored, so a producer can
add optional fields without breaking us. What we do read is validated
strictly; a message that fails is poison, retrying cannot fix it."""

import uuid
from datetime import UTC, datetime
from typing import Annotated, Any, Literal

from pydantic import BaseModel, ConfigDict, Field

from payments.models import Payment

ORDER_PLACED_SUBJECT = "orders.order.placed"
REFUND_REQUESTED_SUBJECT = "orders.refund.requested"

SUCCEEDED_SUBJECT = "payments.payment.succeeded"
FAILED_SUBJECT = "payments.payment.failed"
REFUNDED_SUBJECT = "payments.payment.refunded"

Currency = Annotated[str, Field(pattern=r"^[A-Z]{3}$")]
Cents = Annotated[int, Field(ge=0, strict=True)]


class _In(BaseModel):
    model_config = ConfigDict(extra="ignore", frozen=True, populate_by_name=True)


class OrderPlacedData(_In):
    order_id: uuid.UUID = Field(alias="orderId")
    buyer_id: str = Field(alias="buyerId", min_length=1)
    total_cents: Cents = Field(alias="totalCents")
    currency: Currency
    payment_token: str | None = Field(default=None, alias="paymentToken")


class RefundRequestedData(_In):
    order_id: uuid.UUID = Field(alias="orderId")
    payment_id: uuid.UUID = Field(alias="paymentId")
    amount_cents: Cents = Field(alias="amountCents")
    currency: Currency
    # Not acted on: orders keeps the cause. A cause outside the contract is poison.
    reason: Literal["hold_lapsed", "event_cancelled"]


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
