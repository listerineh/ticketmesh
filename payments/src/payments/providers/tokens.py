"""Simulated charges by token, for ticketmesh's own e2e and load tests.

The outcome comes from the token the client sends, like a PSP's test tokens:

  tok_ok        approved
  tok_declined  declined (terminal)
  tok_flaky     transient failure on the first attempts, then approved
  anything else declined as invalid_token (also: no token at all)

Like a real PSP it is idempotent on the key we send (the order id for a
charge, the payment id for a refund): asking twice returns the first answer
and moves money once.
"""

import uuid

from payments.providers import Charge, Decision, ProviderUnavailableError, Refund, RefundStatus

FLAKY_SUCCEEDS_ON_ATTEMPT = 3


class SimulatedProvider:
    def __init__(self) -> None:
        self._charges: dict[str, Charge] = {}
        self._refunds: dict[str, Refund] = {}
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

    async def refund(self, *, idempotency_key: str, charge_ref: str, amount_cents: int) -> Refund:
        self.refund_calls += 1
        made = Refund(f"re_{uuid.uuid4().hex[:24]}", charge_ref, amount_cents, "", RefundStatus.SUCCEEDED)
        return self._refunds.setdefault(idempotency_key, made)
