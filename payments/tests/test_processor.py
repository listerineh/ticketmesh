"""Processor paths that never touch the database."""

import uuid
from itertools import permutations
from typing import Any

import pytest

from payments.models import OutboxMessage, Payment
from payments.processor import REFUNDED_AS, Outcome, Processor, payment_id_for
from payments.providers import Refund, RefundStatus


class Boom:
    def __call__(self, *a: Any, **kw: Any) -> Any:
        raise AssertionError("the database must not be touched")


async def test_unparseable_and_unknown_messages_are_poison() -> None:
    p = Processor(Boom(), Boom())  # type: ignore[arg-type]
    assert (await p.process("orders.order.placed", b"not json")).outcome == Outcome.POISON
    bad = b'{"id": "11111111-1111-4111-8111-111111111111", "specversion": "1.0"}'
    res = await p.process("orders.order.placed", bad)
    assert res.outcome == Outcome.POISON and res.message_id == "11111111-1111-4111-8111-111111111111"
    assert (await p.process("orders.something.else", b"{}")).outcome == Outcome.POISON


def test_payment_id_is_stable_per_order() -> None:
    o = uuid.uuid4()
    assert payment_id_for(o) == payment_id_for(o) != payment_id_for(uuid.uuid4())


NEWS = [RefundStatus.PENDING, RefundStatus.SUCCEEDED, RefundStatus.FAILED]


@pytest.mark.parametrize("order", [o for n in (1, 2, 3) for o in permutations(NEWS, n)])
def test_a_refund_ends_the_same_whatever_order_its_news_comes_in(order: tuple[RefundStatus, ...]) -> None:
    p = Processor(Boom(), None)  # type: ignore[arg-type]
    sent: list[OutboxMessage] = []

    class Rows:
        add = sent.append

    oid = uuid.uuid4()
    pay = Payment(id=payment_id_for(oid), order_id=oid, amount_cents=100, currency="USD", status="refunding")
    for status in [*order, *order]:
        p._move_refund(Rows(), pay, Refund("re_1", "pi_1", 100, "USD", status))  # type: ignore[arg-type]
    furthest = max(order, key=NEWS.index)
    assert pay.status == REFUNDED_AS[furthest] and pay.refund_ref == "re_1"
    # Each end is told once, and a success not at all once we know it failed.
    until_failed = order[: order.index(RefundStatus.FAILED)] if RefundStatus.FAILED in order else order
    told = ["refunded"] * (RefundStatus.SUCCEEDED in until_failed) + ["refund_failed"] * (RefundStatus.FAILED in order)
    assert [m.subject.removeprefix("payments.payment.") for m in sent] == told
