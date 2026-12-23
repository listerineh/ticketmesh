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

from orders.events import (
    EventCancelled,
    PaymentActionRequired,
    PaymentFailed,
    PaymentRefunded,
    PaymentSucceeded,
    order_outcome,
    refund_requested,
)
from orders.models import Order, OrderStatus, RefundCause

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


def test_the_shared_cancelled_event_is_valid_and_parses() -> None:
    ev = example("catalog.event.cancelled")
    assert list(validator("catalog.event.cancelled").iter_errors(ev)) == []
    parsed = EventCancelled.model_validate(ev)
    assert str(parsed.data.event_id) == ev["data"]["eventId"] and parsed.data.reason == ev["data"]["reason"]
    for bad in ({"reason": ""}, {"reason": "x" * 501}, {"eventId": "nope"}):
        with pytest.raises(ValidationError):
            EventCancelled.model_validate({**ev, "data": {**ev["data"], **bad}})


@pytest.mark.parametrize("cause", list(RefundCause))
def test_refund_requested_validates_and_matches_the_shared_example(cause: RefundCause) -> None:
    order = Order(
        id=uuid.uuid4(),
        buyer_id="u-1",
        event_id=uuid.uuid4(),
        seat_ids=["main-A-1"],
        status=OrderStatus.REFUNDING,
        refund_cause=cause,
        total_cents=10000,
        currency="USD",
    )
    env = refund_requested(order, uuid.uuid4(), datetime(2027, 1, 1, 12, 0, tzinfo=UTC))
    v = validator("orders.refund.requested")
    assert [e.message for e in v.iter_errors(env)] == []
    assert env["data"]["reason"] == cause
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
        (
            finished(
                OrderStatus.REFUNDED, payment_id=uuid.uuid4(), refund_cause="event_cancelled", refund_message="Ill."
            ),
            "orders.order.refunded",
        ),
    ],
)
def test_outcome_events_validate_and_match_their_shared_examples(order: Order, subject: str) -> None:
    got_subject, env = order_outcome(order, datetime(2027, 1, 1, 12, 0, tzinfo=UTC))
    assert got_subject == subject
    assert [e.message for e in validator(subject).iter_errors(env)] == []
    shared = example(subject)
    assert set(env["data"]) == set(shared["data"]), "producer and shared example drifted"
    assert env["data"]["buyerId"] == "u-1"


def test_refunded_says_why_and_a_free_order_has_no_payment() -> None:
    now = datetime(2027, 1, 1, 12, 0, tzinfo=UTC)
    lapsed = finished(OrderStatus.REFUNDED, payment_id=uuid.uuid4(), refund_cause=RefundCause.HOLD_LAPSED)
    _, env = order_outcome(lapsed, now)
    assert env["data"]["refund"] == {"cause": "hold_lapsed", "message": None}
    assert validator("orders.order.refunded").is_valid(env)
    free = finished(OrderStatus.REFUNDED, total_cents=0, refund_cause="event_cancelled", refund_message="Ill.")
    _, env = order_outcome(free, now)
    assert "paymentId" not in env["data"] and env["data"]["refund"] == {"cause": "event_cancelled", "message": "Ill."}
    assert [e.message for e in validator("orders.order.refunded").iter_errors(env)] == []


def test_an_outcome_of_places_only_validates() -> None:
    zones = [{"zoneId": "pista", "quantity": 2, "priceCents": 1500}]
    order = finished(OrderStatus.PAID, payment_id=uuid.uuid4(), seat_ids=[], zones=zones)
    subject, env = order_outcome(order, datetime(2027, 1, 1, 12, 0, tzinfo=UTC))
    assert env["data"]["seatIds"] == [] and env["data"]["zones"] == zones
    assert [e.message for e in validator(subject).iter_errors(env)] == []


def test_a_free_order_is_paid_with_no_payment_id() -> None:
    order = finished(OrderStatus.PAID, total_cents=0, subtotal_cents=5000, discount_cents=5000)
    order.referral_code, order.referral_label = "RADIO-K7Q", "Radio K"
    subject, env = order_outcome(order, datetime(2027, 1, 1, 12, 0, tzinfo=UTC))
    assert subject == "orders.order.paid" and "paymentId" not in env["data"]
    assert env["data"]["referral"] == {"code": "RADIO-K7Q", "discountCents": 5000, "tickets": 2}
    assert [e.message for e in validator(subject).iter_errors(env)] == []


def test_the_code_rides_on_paid_even_when_its_cap_was_reached() -> None:
    zones = [{"zoneId": "pista", "quantity": 3, "priceCents": 1500}]
    order = finished(OrderStatus.PAID, payment_id=uuid.uuid4(), zones=zones, subtotal_cents=10000, discount_cents=0)
    order.referral_code = "RADIO-K7Q"
    _, env = order_outcome(order, datetime(2027, 1, 1, 12, 0, tzinfo=UTC))
    assert env["data"]["referral"] == {"code": "RADIO-K7Q", "discountCents": 0, "tickets": 5}
    assert validator("orders.order.paid").is_valid(env)
    expired = finished(OrderStatus.EXPIRED, referral_code="RADIO-K7Q")
    assert "referral" not in order_outcome(expired, datetime.now(UTC))[1]["data"]


def test_paid_still_refuses_a_bad_referral() -> None:
    order = finished(OrderStatus.PAID, payment_id=uuid.uuid4(), referral_code="RADIO-K7Q", discount_cents=0)
    _, env = order_outcome(order, datetime.now(UTC))
    for bad in ({"code": "radio", "discountCents": 0, "tickets": 1}, {"code": "RADIO-K7Q", "discountCents": 0}):
        env["data"]["referral"] = bad
        assert not validator("orders.order.paid").is_valid(env)


def test_the_payment_page_is_read_and_never_printed() -> None:
    ev = example("payments.payment.action_required")
    assert list(validator("payments.payment.action_required").iter_errors(ev)) == []
    data = PaymentActionRequired.model_validate(ev).data
    assert data.url == ev["data"]["url"] and data.url not in repr(data)
    ev["data"]["url"] = "ftp://pay.example/cs_secret"
    with pytest.raises(ValidationError) as e:
        PaymentActionRequired.model_validate(ev)
    assert "cs_secret" not in str(e.value), "the error is logged and goes with the dead letter"
