"""Turns one consumed message into at most one effect.

For a charge (orders.order.placed):
  1. parse strictly; a bad message is poison (retrying cannot fix it);
  2. already in the inbox, or the order already has a payment: nothing to do;
  3. call the provider OUTSIDE any transaction (it is slow and remote), with
     the order id as its idempotency key, so a retry never charges twice;
  4. one transaction: inbox row + payment row (UNIQUE order_id) + outbox
     event. Either all of it commits or none of it does.

A refund (orders.refund.requested) follows the same shape, keyed by the
payment id, and only moves a payment from succeeded to refunded.
"""

import json
import uuid
from collections.abc import Callable
from dataclasses import dataclass
from datetime import UTC, datetime
from enum import StrEnum
from typing import Any, Protocol

from opentelemetry import propagate
from pydantic import ValidationError
from sqlalchemy import select, update
from sqlalchemy.dialects.postgresql import insert
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from payments.events import (
    FAILED_SUBJECT,
    ORDER_PLACED_SUBJECT,
    REFUND_REQUESTED_SUBJECT,
    REFUNDED_SUBJECT,
    SUCCEEDED_SUBJECT,
    OrderPlaced,
    RefundRequested,
    payment_failed,
    payment_refunded,
    payment_succeeded,
)
from payments.models import InboxMessage, OutboxMessage, Payment, PaymentStatus
from payments.provider import Charge, Decision

# Payment ids derive from the order id: every retry computes the same one.
PAYMENT_NAMESPACE = uuid.UUID("2f1d6c1e-6b0a-4c4e-9a7e-5d3b8f0e1a42")


class Outcome(StrEnum):
    ACK = "ack"
    RETRY = "retry"  # transient: redeliver later
    POISON = "poison"  # will never succeed: dead-letter it


@dataclass(frozen=True)
class Result:
    outcome: Outcome
    message_id: str
    duplicate: bool = False
    err: Exception | None = None


class PoisonMessageError(Exception):
    pass


class Provider(Protocol):
    async def charge(
        self, *, idempotency_key: str, amount_cents: int, currency: str, token: str | None, attempt: int
    ) -> Charge: ...

    async def refund(self, *, idempotency_key: str, charge_ref: str, amount_cents: int) -> str: ...


def payment_id_for(order_id: uuid.UUID) -> uuid.UUID:
    return uuid.uuid5(PAYMENT_NAMESPACE, str(order_id))


def _peek_id(data: bytes) -> str:
    try:
        return str(json.loads(data).get("id", ""))
    except Exception:
        return ""


def _traceparent() -> str | None:
    carrier: dict[str, str] = {}
    propagate.inject(carrier)
    return carrier.get("traceparent")


class Processor:
    def __init__(
        self,
        sessions: async_sessionmaker[AsyncSession],
        provider: Provider,
        *,
        clock: Callable[[], datetime] = lambda: datetime.now(UTC),
    ) -> None:
        self._sessions = sessions
        self._provider = provider
        self._clock = clock

    async def process(self, subject: str, data: bytes, *, attempt: int = 1) -> Result:
        try:
            if subject == ORDER_PLACED_SUBJECT:
                return await self._charge(OrderPlaced.model_validate_json(data), attempt)
            if subject == REFUND_REQUESTED_SUBJECT:
                return await self._refund(RefundRequested.model_validate_json(data))
            raise PoisonMessageError(f"unexpected subject {subject}")
        except (ValidationError, PoisonMessageError) as e:
            return Result(Outcome.POISON, _peek_id(data), err=e)
        except Exception as e:
            # Provider timeouts, database or network trouble: try again later.
            return Result(Outcome.RETRY, _peek_id(data), err=e)

    async def _seen(self, s: AsyncSession, message_id: uuid.UUID) -> bool:
        return await s.get(InboxMessage, message_id) is not None

    async def _record(self, s: AsyncSession, message_id: uuid.UUID, subject: str) -> bool:
        """Inbox insert; False when another delivery already recorded it."""
        row = await s.execute(
            insert(InboxMessage)
            .values(message_id=message_id, subject=subject)
            .on_conflict_do_nothing()
            .returning(InboxMessage.message_id)
        )
        return row.first() is not None

    def _emit(self, s: AsyncSession, subject: str, envelope: dict[str, Any]) -> None:
        s.add(
            OutboxMessage(id=uuid.UUID(envelope["id"]), subject=subject, payload=envelope, traceparent=_traceparent())
        )

    async def _charge(self, ev: OrderPlaced, attempt: int) -> Result:
        msg_id, d = str(ev.id), ev.data
        async with self._sessions() as s:
            if await self._seen(s, ev.id):
                return Result(Outcome.ACK, msg_id, duplicate=True)
            paid = (await s.execute(select(Payment.id).where(Payment.order_id == d.order_id))).first()

        charge = None
        if paid is None:
            charge = await self._provider.charge(
                idempotency_key=f"order-{d.order_id}",
                amount_cents=d.total_cents,
                currency=d.currency,
                token=d.payment_token,
                attempt=attempt,
            )

        async with self._sessions.begin() as s:
            if not await self._record(s, ev.id, ORDER_PLACED_SUBJECT):
                return Result(Outcome.ACK, msg_id, duplicate=True)
            if charge is None:
                return Result(Outcome.ACK, msg_id, duplicate=True)  # another event already paid this order
            approved = charge.decision == Decision.APPROVED
            payment = Payment(
                id=payment_id_for(d.order_id),
                order_id=d.order_id,
                buyer_id=d.buyer_id,
                amount_cents=d.total_cents,
                currency=d.currency,
                status=PaymentStatus.SUCCEEDED if approved else PaymentStatus.FAILED,
                failure_reason=None if approved else str(charge.decision),
                provider_ref=charge.ref,
            )
            fields = {
                c: getattr(payment, c) for c in Payment.__table__.columns.keys() if getattr(payment, c) is not None
            }
            inserted = await s.execute(
                insert(Payment)
                .values(**fields)
                .on_conflict_do_nothing(index_elements=["order_id"])
                .returning(Payment.id)
            )
            if inserted.first() is None:
                return Result(Outcome.ACK, msg_id, duplicate=True)  # a concurrent delivery won
            now = self._clock()
            if approved:
                self._emit(s, SUCCEEDED_SUBJECT, payment_succeeded(payment, now))
            else:
                self._emit(s, FAILED_SUBJECT, payment_failed(payment, now))
        return Result(Outcome.ACK, msg_id)

    async def _refund(self, ev: RefundRequested) -> Result:
        msg_id, d = str(ev.id), ev.data
        async with self._sessions() as s:
            if await self._seen(s, ev.id):
                return Result(Outcome.ACK, msg_id, duplicate=True)
            payment = await s.get(Payment, d.payment_id)
        if payment is None or payment.order_id != d.order_id:
            raise PoisonMessageError(f"no payment {d.payment_id} for order {d.order_id}")
        if (payment.amount_cents, payment.currency) != (d.amount_cents, d.currency):
            raise PoisonMessageError("refund amount does not match the payment")
        if payment.status == PaymentStatus.FAILED:
            raise PoisonMessageError("a failed payment has nothing to refund")

        if payment.status == PaymentStatus.SUCCEEDED:
            assert payment.provider_ref
            await self._provider.refund(
                idempotency_key=f"refund-{payment.id}", charge_ref=payment.provider_ref, amount_cents=d.amount_cents
            )

        async with self._sessions.begin() as s:
            if not await self._record(s, ev.id, REFUND_REQUESTED_SUBJECT):
                return Result(Outcome.ACK, msg_id, duplicate=True)
            moved = await s.execute(
                update(Payment)
                .where(Payment.id == payment.id, Payment.status == PaymentStatus.SUCCEEDED)
                .values(status=PaymentStatus.REFUNDED)
                .returning(Payment.id)
            )
            if moved.first() is None:
                return Result(Outcome.ACK, msg_id, duplicate=True)  # already refunded
            payment.status = PaymentStatus.REFUNDED
            self._emit(s, REFUNDED_SUBJECT, payment_refunded(payment, self._clock()))
        return Result(Outcome.ACK, msg_id)
