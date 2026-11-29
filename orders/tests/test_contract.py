"""Producer side of orders.order.placed v1: what we build must validate
against contracts/events/, the file payments will test against."""

import copy
import json
import uuid
from datetime import UTC, datetime
from pathlib import Path
from typing import Any

import pytest
from jsonschema import Draft202012Validator, FormatChecker

from orders.events import order_placed
from orders.models import Order, OrderStatus

CONTRACTS = Path(__file__).resolve().parents[2] / "contracts" / "events"
SCHEMA = json.loads((CONTRACTS / "orders.order.placed.v1.schema.json").read_text())
VALIDATOR = Draft202012Validator(SCHEMA, format_checker=FormatChecker())


def awaiting_payment() -> Order:
    return Order(
        id=uuid.uuid4(),
        buyer_id="u-123",
        event_id=uuid.uuid4(),
        seat_ids=["main-A-1", "main-A-2"],
        status=OrderStatus.AWAITING_PAYMENT,
        hold_id=uuid.uuid4(),
        total_cents=10000,
        currency="USD",
        hold_expires_at=datetime(2027, 1, 1, 12, 10, tzinfo=UTC),
    )


def test_payment_token_is_optional_and_validated() -> None:
    order = awaiting_payment()
    order.payment_token = "tok_ok"
    with_token = order_placed(order, datetime.now(UTC))
    assert with_token["data"]["paymentToken"] == "tok_ok"
    assert VALIDATOR.is_valid(with_token)
    assert "paymentToken" not in order_placed(awaiting_payment(), datetime.now(UTC))["data"]
    with_token["data"]["paymentToken"] = "4111111111111111"  # a card number must never fit
    assert not VALIDATOR.is_valid(with_token)


def test_envelope_validates() -> None:
    env = order_placed(awaiting_payment(), datetime(2027, 1, 1, 12, 0, tzinfo=UTC))
    errors = [e.message for e in VALIDATOR.iter_errors(env)]
    assert errors == []
    assert env["time"].endswith("Z") and env["data"]["holdExpiresAt"] == "2027-01-01T12:10:00Z"


@pytest.mark.parametrize(
    "mutate",
    [
        lambda e: e["data"].update(price=1),
        lambda e: e.update(type="ticketmesh.orders.order.placed.v2"),
        lambda e: e["data"].update(currency="usd"),
        lambda e: e["data"].update(seatIds=["a", "a"]),
    ],
)
def test_schema_rejects_drift(mutate: Any) -> None:
    env = copy.deepcopy(order_placed(awaiting_payment(), datetime.now(UTC)))
    mutate(env)
    assert not VALIDATOR.is_valid(env)
