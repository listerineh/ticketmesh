"""The simulated provider: outcome by token, idempotent by key."""

import pytest

from payments.providers import Decision, ProviderUnavailableError, RefundStatus
from payments.providers.tokens import FLAKY_SUCCEEDS_ON_ATTEMPT, SimulatedProvider


async def charge(p: SimulatedProvider, token: str | None, key: str = "order-1", attempt: int = 1) -> Decision:
    return (
        await p.charge(idempotency_key=key, amount_cents=100, currency="USD", token=token, attempt=attempt)
    ).decision


@pytest.mark.parametrize(
    ("token", "decision"),
    [
        ("tok_ok", Decision.APPROVED),
        ("tok_declined", Decision.DECLINED),
        ("tok_unknown", Decision.INVALID_TOKEN),
        (None, Decision.INVALID_TOKEN),
    ],
)
async def test_outcome_comes_from_the_token(token: str | None, decision: Decision) -> None:
    assert await charge(SimulatedProvider(), token) == decision


async def test_flaky_fails_transiently_then_approves() -> None:
    p = SimulatedProvider()
    for attempt in range(1, FLAKY_SUCCEEDS_ON_ATTEMPT):
        with pytest.raises(ProviderUnavailableError):
            await charge(p, "tok_flaky", attempt=attempt)
    assert await charge(p, "tok_flaky", attempt=FLAKY_SUCCEEDS_ON_ATTEMPT) == Decision.APPROVED


async def test_same_key_returns_the_first_answer() -> None:
    p = SimulatedProvider()
    first = await p.charge(idempotency_key="order-1", amount_cents=100, currency="USD", token="tok_ok", attempt=1)
    again = await p.charge(idempotency_key="order-1", amount_cents=100, currency="USD", token="tok_declined", attempt=1)
    assert again == first and first.ref.startswith("ch_")
    r1 = await p.refund(idempotency_key="refund-1", charge_ref=first.ref, amount_cents=100)
    r2 = await p.refund(idempotency_key="refund-1", charge_ref=first.ref, amount_cents=100)
    assert r1 == r2 and r1.ref.startswith("re_") and r1.status == RefundStatus.SUCCEEDED
