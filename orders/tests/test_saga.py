"""Saga paths that never touch the database."""

import json
from pathlib import Path
from typing import Any

import pytest

from orders.saga import Outcome, PaymentSaga

EXAMPLES = Path(__file__).resolve().parents[2] / "contracts" / "events" / "examples"


class Boom:
    def __call__(self, *a: Any, **kw: Any) -> Any:
        raise AssertionError("the database must not be touched")


# payments sends these for reporting, and orders-payments listens to payments.payment.>.
@pytest.mark.parametrize("subject", ["payments.payment.refund_failed", "payments.payment.attempt_refused"])
async def test_what_payments_tells_reporting_passes_by(subject: str) -> None:
    body = (EXAMPLES / f"{subject}.v1.json").read_bytes()
    res = await PaymentSaga(Boom(), Boom()).process(subject, body)  # type: ignore[arg-type]
    assert res.outcome == Outcome.ACK and res.message_id == json.loads(body)["id"]


async def test_a_subject_nobody_told_us_about_is_poison() -> None:
    res = await PaymentSaga(Boom(), Boom()).process("payments.payment.later", b"{}")  # type: ignore[arg-type]
    assert res.outcome == Outcome.POISON
