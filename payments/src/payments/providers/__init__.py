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


@dataclass(frozen=True)
class PaidSession:
    """A session the buyer paid, as the provider tells it."""

    session_ref: str
    payment_id: str  # what we sent as the session's reference; not ours to trust
    payment_ref: str  # what a refund will name
    amount_cents: int
    currency: str


class SessionStatus(StrEnum):
    OPEN = "open"  # it can still be paid
    EXPIRED = "expired"  # closed unpaid: it can never be paid
    PAID = "paid"
    UNKNOWN = "unknown"  # the provider has no such session, so nobody can pay it either


@dataclass(frozen=True)
class SessionView:
    status: SessionStatus
    paid: PaidSession | None = None  # set when, and only when, the status is PAID


class RefundStatus(StrEnum):
    PENDING = "pending"  # the provider has it; it can take days
    SUCCEEDED = "succeeded"  # the money went back, though it may still fail later
    FAILED = "failed"  # the money came back to us; the same refund never moves again


@dataclass(frozen=True)
class Refund:
    ref: str
    payment_ref: str  # the charge it gives back
    amount_cents: int
    currency: str
    status: RefundStatus


class Refunds(Protocol):
    async def refund(self, *, idempotency_key: str, charge_ref: str, amount_cents: int) -> Refund: ...


class TokenProvider(Refunds, Protocol):
    async def charge(
        self, *, idempotency_key: str, amount_cents: int, currency: str, token: str | None, attempt: int
    ) -> Charge: ...


class HostedProvider(Refunds, Protocol):
    async def open_session(self, request: SessionRequest) -> Session:
        """The same payment id always answers with the same session."""
        ...

    async def read_session(self, ref: str) -> SessionView: ...

    async def close_session(self, ref: str) -> SessionView:
        """No one can pay it from here on: EXPIRED or UNKNOWN, or PAID when the
        buyer got there first. Never OPEN: that raises. Closing it again answers the same."""
        ...

    async def read_refund(self, ref: str) -> Refund: ...
