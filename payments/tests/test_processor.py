"""Processor paths that never touch the database."""

from typing import Any

from payments.processor import Outcome, Processor, payment_id_for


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
    import uuid

    o = uuid.uuid4()
    assert payment_id_for(o) == payment_id_for(o) != payment_id_for(uuid.uuid4())
