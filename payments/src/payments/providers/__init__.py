"""The payment provider as payments sees it (ADR 0016).

Two ways to pay, two ports:
- hosted: the buyer pays on the provider's own page, and its signed webhook
  says so later (stripe.py, against Stripe or psp-sandbox);
- token: the answer comes at once, from a test token (tokens.py). Only for
  ticketmesh's own e2e and load tests, where PAYMENTS_ALLOW_TOKENS is on.
"""

import uuid
from dataclasses import dataclass, field
from datetime import datetime
from enum import StrEnum
from typing import Protocol


class ProviderUnavailableError(Exception):
    """Transient: the same request may succeed later."""


class ProviderRefusedError(Exception):
    """The provider will not take this request, however often it is sent."""


class Decision(StrEnum):
    APPROVED = "approved"
    DECLINED = "declined"
    INVALID_TOKEN = "invalid_token"  # noqa: S105 - an outcome name, not a secret


@dataclass(frozen=True)
class Charge:
    decision: Decision
    ref: str  # the provider's charge id


@dataclass(frozen=True)
class SessionRequest:
    payment_id: uuid.UUID
    amount_cents: int
    currency: str
    description: str
    locale: str
    success_url: str
    cancel_url: str
    expires_at: datetime


@dataclass(frozen=True)
class Session:
    ref: str
    # Whoever holds the link can pay the order: it stays out of logs, so out of repr too.
    url: str = field(repr=False)


class Refunds(Protocol):
    async def refund(self, *, idempotency_key: str, charge_ref: str, amount_cents: int) -> str: ...


class TokenProvider(Refunds, Protocol):
    async def charge(
        self, *, idempotency_key: str, amount_cents: int, currency: str, token: str | None, attempt: int
    ) -> Charge: ...


class HostedProvider(Refunds, Protocol):
    async def open_session(self, request: SessionRequest) -> Session:
        """The same payment id always answers with the same session."""
        ...
