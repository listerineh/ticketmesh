"""Finds the payments whose webhook never came, by asking the provider.

A webhook can be lost: the provider gives up, or we were down for all its
tries. So every payment that has waited a while on the provider's page is
asked about, the least recently asked first, until it ends.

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
from datetime import UTC, datetime, timedelta
from typing import Protocol

import structlog
from sqlalchemy import func, or_, select
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from payments.models import Payment, PaymentStatus
from payments.providers import ProviderUnavailableError, SessionStatus, SessionView

log = structlog.get_logger("payments.checker")

# Stripe's sandbox takes 25 requests a second, and checkouts need them more than we do.
PAUSE_S = 0.1
BUDGET_S = 20.0


class Reader(Protocol):
    async def read_session(self, ref: str) -> SessionView: ...


# (payment id, what the provider said) -> whether the payment ended here.
Conclude = Callable[[uuid.UUID, SessionView], Awaitable[bool]]


class Checker:
    def __init__(
        self,
        sessions: async_sessionmaker[AsyncSession],
        provider: Reader,
        conclude: Conclude,
        *,
        after_s: float = 60,
        every_s: float = 30,
        pause_s: float = PAUSE_S,
        budget_s: float = BUDGET_S,
        clock: Callable[[], datetime] = lambda: datetime.now(UTC),
        monotonic: Callable[[], float] = time.monotonic,
    ) -> None:
        self._sessions = sessions
        self._provider = provider
        self._conclude = conclude
        self._after = timedelta(seconds=after_s)
        self._every = timedelta(seconds=every_s)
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
            claimed = await self._claim(started)
            if claimed is None:
                break
            payment_id, session_ref = claimed
            asked += 1
            try:
                view = await self._provider.read_session(session_ref)
                if view.status != SessionStatus.OPEN:
                    await self._conclude(payment_id, view)
            except ProviderUnavailableError as e:
                # Down, or asking us to slow down: the rest can wait for the next pass.
                log.warning("check stopped: provider unavailable", payment_id=str(payment_id), err=str(e))
                break
            except Exception as e:
                # Its turn comes again; it must not keep the others from theirs.
                log.error("payment not checked", payment_id=str(payment_id), err=str(e))
            await self._sleep(self._pause)
        return asked

    async def _claim(self, started: datetime) -> tuple[uuid.UUID, str] | None:
        async with self._sessions.begin() as s:
            payment = (
                await s.execute(
                    select(Payment)
                    .where(
                        Payment.status == PaymentStatus.PENDING,
                        # Without a session there is no page to pay on: the order's own end closes it.
                        Payment.session_ref.is_not(None),
                        Payment.created_at <= started - self._after,
                        or_(Payment.checked_at.is_(None), Payment.checked_at <= started - self._every),
                    )
                    .order_by(func.coalesce(Payment.checked_at, Payment.created_at))
                    .limit(1)
                    .with_for_update(skip_locked=True)
                )
            ).scalar_one_or_none()
            if payment is None:
                return None
            payment.checked_at = self._clock()
            assert payment.session_ref is not None
            return payment.id, payment.session_ref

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
