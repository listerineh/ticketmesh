"""Both sides of the payments contracts against contracts/events/:

- consumer: the shared examples orders publishes must parse;
- producer: every event we build must validate against its schema."""

import copy
import json
import uuid
from datetime import UTC, datetime
from pathlib import Path
from typing import Any

import pytest
from jsonschema import Draft202012Validator, FormatChecker
from pydantic import ValidationError

from payments.events import (
    OrderExpired,
    OrderPlaced,
    RefundRequested,
    payment_action_required,
    payment_attempt_refused,
    payment_failed,
    payment_refund_failed,
    payment_refunded,
    payment_succeeded,
)
from payments.models import Payment, PaymentStatus

CONTRACTS = Path(__file__).resolve().parents[2] / "contracts" / "events"


def validator(name: str) -> Draft202012Validator:
    schema = json.loads((CONTRACTS / f"{name}.v1.schema.json").read_text())
    return Draft202012Validator(schema, format_checker=FormatChecker())


def example(name: str) -> dict[str, Any]:
    return json.loads((CONTRACTS / "examples" / f"{name}.v1.json").read_text())  # type: ignore[no-any-return]


def payment(status: str = PaymentStatus.SUCCEEDED, reason: str | None = None) -> Payment:
    return Payment(
        id=uuid.uuid4(),
        order_id=uuid.uuid4(),
        buyer_id="u-1",
        amount_cents=10000,
        currency="USD",
        status=status,
        failure_reason=reason,
    )


@pytest.mark.parametrize(
    "name",
    ["orders.order.placed", "orders.order.expired", "orders.refund.requested", "payments.payment.action_required"],
)
def test_shared_examples_are_valid(name: str) -> None:
    assert list(validator(name).iter_errors(example(name))) == []


def test_order_placed_example_parses() -> None:
    ev = OrderPlaced.model_validate_json(json.dumps(example("orders.order.placed")))
    assert ev.data.total_cents == 10000 and ev.data.currency == "USD" and ev.data.payment_token == "tok_ok"


def test_order_expired_example_parses() -> None:
    ev = example("orders.order.expired")
    assert str(OrderExpired.model_validate_json(json.dumps(ev)).data.order_id) == ev["data"]["orderId"]


def test_refund_requested_example_parses() -> None:
    ev = RefundRequested.model_validate_json(json.dumps(example("orders.refund.requested")))
    assert ev.data.reason == "hold_lapsed" and ev.data.amount_cents == 10000


def test_refund_reasons_are_the_schemas() -> None:
    """Every cause in the contract parses (C23 added event_cancelled); any other is refused by both."""
    for reason in ("hold_lapsed", "event_cancelled"):
        ev = example("orders.refund.requested")
        ev["data"]["reason"] = reason
        assert list(validator("orders.refund.requested").iter_errors(ev)) == []
        assert RefundRequested.model_validate(ev).data.reason == reason
    ev["data"]["reason"] = "changed_my_mind"
    assert list(validator("orders.refund.requested").iter_errors(ev))
    with pytest.raises(ValidationError):
        RefundRequested.model_validate(ev)


def test_tolerant_reader_ignores_new_optional_fields_and_missing_token() -> None:
    ev = example("orders.order.placed")
    ev["data"]["loyaltyPoints"] = 12
    del ev["data"]["paymentToken"]
    assert OrderPlaced.model_validate(ev).data.payment_token is None


@pytest.mark.parametrize(
    "mutate",
    [
        lambda e: e["data"].update(currency="usd"),
        lambda e: e["data"].update(totalCents="100"),
        lambda e: e["data"].update(totalCents=-1),
        lambda e: e["data"].pop("orderId"),
        lambda e: e.update(type="ticketmesh.orders.order.placed.v2"),
    ],
)
def test_what_we_read_is_strict(mutate: Any) -> None:
    ev = copy.deepcopy(example("orders.order.placed"))
    mutate(ev)
    with pytest.raises(ValidationError):
        OrderPlaced.model_validate(ev)


@pytest.mark.parametrize(
    ("name", "build", "p"),
    [
        ("payments.payment.succeeded", payment_succeeded, payment()),
        ("payments.payment.failed", payment_failed, payment(PaymentStatus.FAILED, "declined")),
        ("payments.payment.failed", payment_failed, payment(PaymentStatus.FAILED, "invalid_token")),
        ("payments.payment.refunded", payment_refunded, payment(PaymentStatus.REFUNDED)),
        ("payments.payment.refund_failed", payment_refund_failed, payment(PaymentStatus.REFUND_FAILED)),
        ("payments.payment.attempt_refused", payment_attempt_refused, payment(PaymentStatus.PENDING)),
    ],
)
def test_events_we_emit_validate(name: str, build: Any, p: Payment) -> None:
    env = build(p, datetime(2027, 1, 1, 12, 0, tzinfo=UTC))
    assert [e.message for e in validator(name).iter_errors(env)] == []
    assert env["subject"] == str(p.order_id) and env["time"] == "2027-01-01T12:00:00Z"


RETURN = "http://localhost:5173/es/orders/{orderId}"


@pytest.mark.parametrize(
    ("checkout", "good"),
    [
        ({"returnUrl": RETURN, "locale": "es"}, True),
        ({"returnUrl": "https://tickets.example/orders/{orderId}", "locale": "en"}, True),
        ({"returnUrl": "http://localhost:5173/es/orders/1", "locale": "es"}, False),
        ({"returnUrl": "http://user@localhost:5173/{orderId}", "locale": "es"}, False),
        ({"returnUrl": "javascript:alert({orderId})", "locale": "es"}, False),
        ({"returnUrl": RETURN + "?next=x", "locale": "es"}, False),
        ({"returnUrl": RETURN + "{CHECKOUT_SESSION_ID}", "locale": "es"}, False),
        ({"returnUrl": RETURN, "locale": "fr"}, False),
    ],
)
def test_checkout_is_read_as_the_schema_says(checkout: dict[str, str], good: bool) -> None:
    ev = example("orders.order.placed")
    del ev["data"]["paymentToken"]
    ev["data"].update(checkout=checkout, eventName="Noche de jazz")
    assert (list(validator("orders.order.placed").iter_errors(ev)) == []) is good
    if good:
        data = OrderPlaced.model_validate_json(json.dumps(ev)).data
        assert data.checkout is not None and data.checkout.return_url == checkout["returnUrl"]
    else:
        with pytest.raises(ValidationError):
            OrderPlaced.model_validate(ev)


def test_action_required_validates_and_carries_only_the_link() -> None:
    now = datetime(2027, 1, 1, 12, 0, tzinfo=UTC)
    p = payment(PaymentStatus.PENDING)
    env = payment_action_required(p, "https://pay.example/cs_1", datetime(2027, 1, 1, 12, 10, tzinfo=UTC), now)
    assert [e.message for e in validator("payments.payment.action_required").iter_errors(env)] == []
    assert env["data"] == {
        "paymentId": str(p.id),
        "orderId": str(p.order_id),
        "url": "https://pay.example/cs_1",
        "expiresAt": "2027-01-01T12:10:00Z",
    }
