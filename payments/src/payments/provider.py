"""Simulated payment provider.

Stands in for a real PSP (Stripe, Adyen...). The outcome comes from the
client-side token, like a PSP's test tokens:

  tok_ok        approved
  tok_declined  declined (terminal)
  tok_flaky     transient failure on the first attempts, then approved
  anything else declined as invalid_token (also: no token at all)

Like a real PSP it is idempotent on the key we send (the order id for a
charge, the payment id for a refund): asking twice returns the first answer
and moves money once.
"""

import uuid
from dataclasses import dataclass
from enum import StrEnum

FLAKY_SUCCEEDS_ON_ATTEMPT = 3


class Decision(StrEnum):
    APPROVED = "approved"
    DECLINED = "declined"
    INVALID_TOKEN = "invalid_token"  # noqa: S105 - an outcome name, not a secret


class ProviderUnavailableError(Exception):
    """Transient: the same request may succeed later."""


@dataclass(frozen=True)
class Charge:
    decision: Decision
    ref: str  # the provider's charge id


class SimulatedProvider:
    def __init__(self) -> None:
        self._charges: dict[str, Charge] = {}
        self._refunds: dict[str, str] = {}
        self.charge_calls = 0
        self.refund_calls = 0

    async def charge(
        self, *, idempotency_key: str, amount_cents: int, currency: str, token: str | None, attempt: int
    ) -> Charge:
        self.charge_calls += 1
        if idempotency_key in self._charges:
            return self._charges[idempotency_key]
        match token:
            case "tok_ok":
                decision = Decision.APPROVED
            case "tok_declined":
                decision = Decision.DECLINED
            case "tok_flaky":
                if attempt < FLAKY_SUCCEEDS_ON_ATTEMPT:
                    raise ProviderUnavailableError(f"provider timeout (attempt {attempt})")
                decision = Decision.APPROVED
            case _:
                decision = Decision.INVALID_TOKEN
        charge = Charge(decision, f"ch_{uuid.uuid4().hex[:24]}")
        self._charges[idempotency_key] = charge
        return charge

    async def refund(self, *, idempotency_key: str, charge_ref: str, amount_cents: int) -> str:
        self.refund_calls += 1
        return self._refunds.setdefault(idempotency_key, f"re_{uuid.uuid4().hex[:24]}")
