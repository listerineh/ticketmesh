"""Consumer side of the payments events and producer side of
orders.refund.requested, against contracts/events/."""

import copy
import json
import uuid
from datetime import UTC, datetime
from pathlib import Path
from typing import Any

import pytest
from jsonschema import Draft202012Validator, FormatChecker
from pydantic import ValidationError

from orders.events import PaymentFailed, PaymentRefunded, PaymentSucceeded, order_outcome, refund_requested
from orders.models import Order, OrderStatus

CONTRACTS = Path(__file__).resolve().parents[2] / "contracts" / "events"


def validator(name: str) -> Draft202012Validator:
    return Draft202012Validator(
        json.loads((CONTRACTS / f"{name}.v1.schema.json").read_text()), format_checker=FormatChecker()
    )


def example(name: str) -> dict[str, Any]:
    return json.loads((CONTRACTS / "examples" / f"{name}.v1.json").read_text())  # type: ignore[no-any-return]


PARSERS: list[tuple[str, Any]] = [
    ("payments.payment.succeeded", PaymentSucceeded),
    ("payments.payment.failed", PaymentFailed),
    ("payments.payment.refunded", PaymentRefunded),
]


@pytest.mark.parametrize(("name", "model"), PARSERS)
def test_shared_payment_examples_are_valid_and_parse(name: str, model: Any) -> None:
    ev = example(name)
    assert list(validator(name).iter_errors(ev)) == []
    parsed = model.model_validate(ev)
    assert parsed.data.amount_cents == 10000 and parsed.data.currency == "USD"


def test_failed_reason_is_read() -> None:
    assert PaymentFailed.model_validate(example("payments.payment.failed")).data.reason == "declined"


@pytest.mark.parametrize(
    "mutate",
    [
        lambda e: e["data"].update(reason="fraud"),
        lambda e: e["data"].update(amountCents="10000"),
        lambda e: e["data"].pop("paymentId"),
        lambda e: e.update(type="ticketmesh.payments.payment.failed.v2"),
    ],
)
def test_what_we_read_is_strict(mutate: Any) -> None:
    ev = copy.deepcopy(example("payments.payment.failed"))
    mutate(ev)
    with pytest.raises(ValidationError):
        PaymentFailed.model_validate(ev)


def test_new_optional_fields_are_ignored() -> None:
    ev = example("payments.payment.succeeded")
    ev["data"]["provider"] = "sim"
    assert PaymentSucceeded.model_validate(ev).data.payment_id


def test_refund_requested_validates_and_matches_the_shared_example() -> None:
    order = Order(
        id=uuid.uuid4(),
        buyer_id="u-1",
        event_id=uuid.uuid4(),
        seat_ids=["main-A-1"],
        status=OrderStatus.REFUNDING,
        total_cents=10000,
        currency="USD",
    )
    env = refund_requested(order, uuid.uuid4(), datetime(2027, 1, 1, 12, 0, tzinfo=UTC))
    v = validator("orders.refund.requested")
    assert [e.message for e in v.iter_errors(env)] == []
    shared = example("orders.refund.requested")
    assert set(env) == set(shared) and set(env["data"]) == set(shared["data"])


def finished(status: str, **kw: Any) -> Order:
    order = Order(
        id=uuid.uuid4(),
        buyer_id="u-1",
        event_id=uuid.uuid4(),
        seat_ids=["main-A-1", "main-A-2"],
        status=status,
        total_cents=10000,
        currency="USD",
    )
    for k, v in kw.items():
        setattr(order, k, v)
    return order


@pytest.mark.parametrize(
    ("order", "subject"),
    [
        (finished(OrderStatus.PAID, payment_id=uuid.uuid4()), "orders.order.paid"),
        (finished(OrderStatus.CANCELLED, cancellation_reason="declined"), "orders.order.cancelled"),
        (finished(OrderStatus.EXPIRED), "orders.order.expired"),
        (finished(OrderStatus.REFUNDED, payment_id=uuid.uuid4()), "orders.order.refunded"),
    ],
)
def test_outcome_events_validate_and_match_their_shared_examples(order: Order, subject: str) -> None:
    got_subject, env = order_outcome(order, datetime(2027, 1, 1, 12, 0, tzinfo=UTC))
    assert got_subject == subject
    assert [e.message for e in validator(subject).iter_errors(env)] == []
    shared = example(subject)
    assert set(env["data"]) == set(shared["data"]), "producer and shared example drifted"
    assert env["data"]["buyerId"] == "u-1"


def test_an_outcome_of_places_only_validates() -> None:
    zones = [{"zoneId": "pista", "quantity": 2, "priceCents": 1500}]
    order = finished(OrderStatus.PAID, payment_id=uuid.uuid4(), seat_ids=[], zones=zones)
    subject, env = order_outcome(order, datetime(2027, 1, 1, 12, 0, tzinfo=UTC))
    assert env["data"]["seatIds"] == [] and env["data"]["zones"] == zones
    assert [e.message for e in validator(subject).iter_errors(env)] == []
