"""Finds the payments whose webhook never came, by asking the provider.

A webhook can be lost: the provider gives up, or we were down for all its
tries. So every payment that has waited a while on the provider's page is
asked about, the least recently asked first, until it ends. A refund the
provider still holds is asked about too, once an hour: it can take days.

Replicas share the work through the rows: asking starts by claiming one
payment (SKIP LOCKED, then checked_at), so no two ask about it at once. The
claim commits before the call: a crash only means it is asked about again.

One pass is bounded in rate and time. The provider has its own limit, and on
GCP a pass runs inside a scheduler's request (main.py).
"""

import asyncio
import time
import uuid
from collections.abc import Awaitable, Callable
from dataclasses import dataclass
from datetime import UTC, datetime, timedelta
from typing import Protocol

import structlog
from sqlalchemy import ColumnElement, and_, func, or_, select
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker
from sqlalchemy.orm import InstrumentedAttribute

from payments.models import Payment, PaymentStatus
from payments.providers import ProviderUnavailableError, Refund, RefundStatus, SessionStatus, SessionView

log = structlog.get_logger("payments.checker")

# Stripe's sandbox takes 25 requests a second, and checkouts need them more than we do.
PAUSE_S = 0.1
BUDGET_S = 20.0
REFUNDS_EVERY_S = 3600.0


class Reader(Protocol):
    async def read_session(self, ref: str) -> SessionView: ...

    async def read_refund(self, ref: str) -> Refund: ...


# (payment id, what the provider said) -> whether the payment ended here.
Conclude = Callable[[uuid.UUID, SessionView], Awaitable[bool]]
Follow = Callable[[uuid.UUID, Refund], Awaitable[bool]]


@dataclass(frozen=True)
class Waiting:
    payment_id: uuid.UUID
    ref: str  # its session's, or its refund's
    is_refund: bool = False


class Checker:
    def __init__(
        self,
        sessions: async_sessionmaker[AsyncSession],
        provider: Reader,
        conclude: Conclude,
        follow: Follow,
        *,
        after_s: float = 60,
        every_s: float = 30,
        refunds_every_s: float = REFUNDS_EVERY_S,
        pause_s: float = PAUSE_S,
        budget_s: float = BUDGET_S,
        clock: Callable[[], datetime] = lambda: datetime.now(UTC),
        monotonic: Callable[[], float] = time.monotonic,
    ) -> None:
        self._sessions = sessions
        self._provider = provider
        self._conclude = conclude
        self._follow = follow
        self._after = timedelta(seconds=after_s)
        self._every = timedelta(seconds=every_s)
        self._refunds_every = timedelta(seconds=refunds_every_s)
        self._pause = pause_s
        self._budget = budget_s
        self._clock = clock
        self._monotonic = monotonic
        self._stopping = asyncio.Event()
        self.running = False

    async def run_once(self) -> int:
        """One pass; returns how many payments were asked about."""
        # Fixed for the whole pass: a payment asked about in it is not asked about again.
        started, end = self._clock(), self._monotonic() + self._budget
        asked = 0
        while not self._stopping.is_set() and self._monotonic() < end:
            waiting = await self._claim(started)
            if waiting is None:
                break
            payment_id = waiting.payment_id
            asked += 1
            try:
                await self._ask(waiting)
            except ProviderUnavailableError as e:
                # Down, or asking us to slow down: the rest can wait for the next pass.
                log.warning("check stopped: provider unavailable", payment_id=str(payment_id), err=str(e))
                break
            except Exception as e:
                # Its turn comes again; it must not keep the others from theirs.
                log.error("payment not checked", payment_id=str(payment_id), err=str(e))
            await self._sleep(self._pause)
        return asked

    async def _ask(self, waiting: Waiting) -> None:
        if waiting.is_refund:
            refund = await self._provider.read_refund(waiting.ref)
            if refund.status != RefundStatus.PENDING:
                await self._follow(waiting.payment_id, refund)
            return
        view = await self._provider.read_session(waiting.ref)
        if view.status != SessionStatus.OPEN:
            await self._conclude(waiting.payment_id, view)

    async def _claim(self, started: datetime) -> Waiting | None:
        """A page first: a buyer is waiting on it."""
        async with self._sessions.begin() as s:
            page = await self._oldest(
                s,
                Payment.created_at,
                Payment.status == PaymentStatus.PENDING,
                # Without a session there is no page to pay on: the order's own end closes it.
                Payment.session_ref.is_not(None),
                Payment.created_at <= started - self._after,
                or_(Payment.checked_at.is_(None), Payment.checked_at <= started - self._every),
            )
            if page is not None:
                assert page.session_ref is not None
                return Waiting(page.id, page.session_ref)
            refunding = await self._oldest(
                s,
                Payment.updated_at,
                Payment.status == PaymentStatus.REFUNDING,
                # Without one the provider never answered: the message that asked is still retried.
                Payment.refund_ref.is_not(None),
                Payment.session_ref.is_not(None),
                or_(
                    and_(Payment.checked_at.is_(None), Payment.updated_at <= started - self._after),
                    Payment.checked_at <= started - self._refunds_every,
                ),
            )
            if refunding is not None:
                assert refunding.refund_ref is not None
                return Waiting(refunding.id, refunding.refund_ref, is_refund=True)
            return None

    async def _oldest(
        self, s: AsyncSession, since: InstrumentedAttribute[datetime], *waits: ColumnElement[bool]
    ) -> Payment | None:
        """The least recently asked that waits, claimed: checked_at says so to the others."""
        payment = (
            await s.execute(
                select(Payment)
                .where(*waits)
                .order_by(func.coalesce(Payment.checked_at, since))
                .limit(1)
                .with_for_update(skip_locked=True)
            )
        ).scalar_one_or_none()
        if payment is not None:
            payment.checked_at = self._clock()
        return payment

    async def run(self) -> None:
        self.running = True
        try:
            while not self._stopping.is_set():
                try:
                    await self.run_once()
                except Exception:
                    log.exception("check failed")
                await self._sleep(self._every.total_seconds())
        finally:
            self.running = False

    async def _sleep(self, seconds: float) -> None:
        try:
            await asyncio.wait_for(self._stopping.wait(), timeout=seconds)
        except TimeoutError:
            pass

    def stop(self) -> None:
        self._stopping.set()
