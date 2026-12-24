"""Turns one consumed message into at most one effect.

For a charge (orders.order.placed):
  1. parse strictly; a bad message is poison (retrying cannot fix it);
  2. already in the inbox, or the order already has a payment: nothing to do;
  3. call the provider OUTSIDE any transaction (it is slow and remote), with
     the order id as its idempotency key, so a retry never charges twice;
  4. one transaction: inbox row + payment row (UNIQUE order_id) + outbox
     event. Either all of it commits or none of it does.

An order that asks for the provider's page (`checkout`, C27) is charged later
instead: see _open_session for the page and settle for the webhook that ends it.

An expired order (orders.order.expired) closes its page: see _expire. The buyer
may have paid first, so the provider's answer decides, never our clock.

A refund (orders.refund.requested) follows the same shape, keyed by the
payment id. The payment is refunding until the provider says the money went
back, which can take days: a webhook (follow_event) or the check (follow) tells.
"""

import json
import uuid
from collections.abc import Callable, Collection
from dataclasses import dataclass
from datetime import UTC, datetime, timedelta
from enum import StrEnum
from typing import Any
from urllib.parse import urlsplit

import structlog
from opentelemetry import metrics, propagate
from pydantic import ValidationError
from sqlalchemy import select, update
from sqlalchemy.dialects.postgresql import insert
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from payments.events import (
    ACTION_REQUIRED_SUBJECT,
    ATTEMPT_REFUSED_SUBJECT,
    FAILED_SUBJECT,
    ORDER_EXPIRED_SUBJECT,
    ORDER_PLACED_SUBJECT,
    REFUND_FAILED_SUBJECT,
    REFUND_REQUESTED_SUBJECT,
    REFUNDED_SUBJECT,
    SUCCEEDED_SUBJECT,
    Checkout,
    OrderExpired,
    OrderPlaced,
    RefundRequested,
    payment_action_required,
    payment_attempt_refused,
    payment_failed,
    payment_refund_failed,
    payment_refunded,
    payment_succeeded,
)
from payments.models import InboxMessage, OutboxMessage, Payment, PaymentStatus
from payments.providers import (
    Charge,
    Decision,
    HostedProvider,
    PaidSession,
    ProviderRefusedError,
    ProviderUnavailableError,
    Refund,
    RefundStatus,
    SessionRequest,
    SessionStatus,
    SessionView,
    TokenProvider,
)

log = structlog.get_logger("payments.processor")
settled_by = metrics.get_meter("payments-processor").create_counter(
    "payments.settled", description="hosted payments that got their money, by who found out"
)

# Payment ids derive from the order id: every retry computes the same one.
PAYMENT_NAMESPACE = uuid.UUID("2f1d6c1e-6b0a-4c4e-9a7e-5d3b8f0e1a42")

# The provider's own floor for a charge, in the currency's cents (C27); orders refuses it first.
MIN_CHARGE_CENTS = 50
# A session cannot be asked to end in under 30 minutes, longer than a hold lasts. The spare
# minute covers our clocks. _expire closes it long before that, when the order expires.
SESSION_OUTLIVES_HOLD = timedelta(minutes=31)
# The only way a refund goes, and what the provider's word makes of the payment.
REFUND_STEPS = (PaymentStatus.REFUNDING, PaymentStatus.REFUNDED, PaymentStatus.REFUND_FAILED)
REFUNDED_AS = {
    RefundStatus.PENDING: PaymentStatus.REFUNDING,
    RefundStatus.SUCCEEDED: PaymentStatus.REFUNDED,
    RefundStatus.FAILED: PaymentStatus.REFUND_FAILED,
}
# What the page says is being bought when the message does not name the event.
DESCRIPTION = {"en": "Tickets", "es": "Entradas"}


class SettledBy(StrEnum):
    """Who told us a hosted payment was paid. Nearly always its webhook: a
    share of the others that grows means webhooks are not arriving."""

    WEBHOOK = "webhook"
    CHECK = "check"  # checker.py asked
    CLOSE = "close"  # the order had expired, and its page would not close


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


class WebhookMismatchError(Exception):
    """A paid session, or a refund, that fits no payment here (yet)."""


@dataclass(frozen=True)
class PaidEvent(PaidSession):
    """What a verified webhook says: this session was paid."""

    event_id: str
    event_type: str


@dataclass(frozen=True)
class RefundEvent(Refund):
    """What a verified webhook says about a refund."""

    event_id: str
    event_type: str


@dataclass(frozen=True)
class RefusedEvent:
    """What a verified webhook says: a card was refused on this payment's page."""

    event_id: str
    event_type: str
    payment_id: uuid.UUID


def payment_id_for(order_id: uuid.UUID) -> uuid.UUID:
    return uuid.uuid5(PAYMENT_NAMESPACE, str(order_id))


def _must_fit(payment: Payment, paid: PaidSession) -> None:
    # No session yet is fine: the buyer was faster than our own second write.
    if payment.session_ref is not None and payment.session_ref != paid.session_ref:
        raise WebhookMismatchError(f"payment {payment.id} has another session")
    if (payment.amount_cents, payment.currency) != (paid.amount_cents, paid.currency):
        raise WebhookMismatchError(f"payment {payment.id} is for another amount")


def _tell(payment_id: uuid.UUID, by: SettledBy) -> None:
    """Only after the commit: a rolled back payment was not settled."""
    settled_by.add(1, {"by": str(by)})
    log.info("payment settled", payment_id=str(payment_id), by=str(by))


def _origin(url: str) -> str:
    parts = urlsplit(url)
    return f"{parts.scheme}://{parts.netloc}"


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
        tokens: TokenProvider | None,
        *,
        hosted: HostedProvider | None = None,
        return_origins: Collection[str] = (),
        clock: Callable[[], datetime] = lambda: datetime.now(UTC),
    ) -> None:
        self._sessions = sessions
        self._tokens = tokens
        self._hosted = hosted
        self._return_origins = frozenset(return_origins)
        self._clock = clock

    async def process(self, subject: str, data: bytes, *, attempt: int = 1) -> Result:
        try:
            if subject == ORDER_PLACED_SUBJECT:
                ev = OrderPlaced.model_validate_json(data)
                if ev.data.checkout is not None:
                    return await self._open_session(ev, ev.data.checkout)
                return await self._charge(ev, attempt)
            if subject == ORDER_EXPIRED_SUBJECT:
                return await self._expire(OrderExpired.model_validate_json(data))
            if subject == REFUND_REQUESTED_SUBJECT:
                return await self._refund(RefundRequested.model_validate_json(data))
            raise PoisonMessageError(f"unexpected subject {subject}")
        except (ValidationError, PoisonMessageError, ProviderRefusedError) as e:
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
        """A test token, answered at once."""
        msg_id, d = str(ev.id), ev.data
        async with self._sessions() as s:
            if await self._seen(s, ev.id):
                return Result(Outcome.ACK, msg_id, duplicate=True)
            paid = (await s.execute(select(Payment.id).where(Payment.order_id == d.order_id))).first()

        charge = None
        if paid is None and self._tokens is None:
            charge = Charge(Decision.INVALID_TOKEN, "")  # tokens are off: nothing to ask, nothing charged
        elif paid is None and self._tokens is not None:
            charge = await self._tokens.charge(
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
                provider_ref=charge.ref or None,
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

    async def _open_session(self, ev: OrderPlaced, checkout: Checkout) -> Result:
        """The provider's own page. The payment is written as pending before the
        provider is called, so a webhook always finds it, and its id is the
        idempotency key, so a crash anywhere ends in the same session."""
        msg_id, d = str(ev.id), ev.data
        async with self._sessions() as s:
            if await self._seen(s, ev.id):
                return Result(Outcome.ACK, msg_id, duplicate=True)
        if self._hosted is None:
            raise PoisonMessageError("no hosted payment provider is configured")
        if _origin(checkout.return_url) not in self._return_origins:
            raise PoisonMessageError("returnUrl's origin is not in PAYMENTS_RETURN_ORIGINS")
        if d.total_cents < MIN_CHARGE_CENTS:
            raise PoisonMessageError(f"{d.total_cents} cents is less than the provider charges")

        payment = Payment(
            id=payment_id_for(d.order_id),
            order_id=d.order_id,
            buyer_id=d.buyer_id,
            amount_cents=d.total_cents,
            currency=d.currency,
            status=PaymentStatus.PENDING,
        )
        if d.hold_expires_at <= self._clock():
            # The seats are going back on sale and the order expires by itself: nobody should pay now.
            async with self._sessions.begin() as s:
                await self._record(s, ev.id, ORDER_PLACED_SUBJECT)
            return Result(Outcome.ACK, msg_id)

        async with self._sessions.begin() as s:
            await s.execute(
                insert(Payment)
                .values(
                    id=payment.id,
                    order_id=payment.order_id,
                    buyer_id=payment.buyer_id,
                    amount_cents=payment.amount_cents,
                    currency=payment.currency,
                    status=payment.status,
                )
                .on_conflict_do_nothing(index_elements=["order_id"])
            )
            waiting = (
                await s.execute(
                    select(Payment.id).where(
                        Payment.id == payment.id,
                        Payment.status == PaymentStatus.PENDING,
                        Payment.session_ref.is_(None),
                    )
                )
            ).first()
            if waiting is None:  # another message for this order got here first
                await self._record(s, ev.id, ORDER_PLACED_SUBJECT)
                return Result(Outcome.ACK, msg_id, duplicate=True)

        back = checkout.return_url.replace("{orderId}", str(d.order_id))
        session = await self._hosted.open_session(
            SessionRequest(
                payment_id=payment.id,
                amount_cents=d.total_cents,
                currency=d.currency,
                description=d.event_name or DESCRIPTION[checkout.locale],
                locale=checkout.locale,
                success_url=f"{back}?payment=done",  # a hint for the page, never a proof
                cancel_url=back,
                # From the message, not the clock: a retry must send the same request.
                expires_at=d.hold_expires_at + SESSION_OUTLIVES_HOLD,
            )
        )

        async with self._sessions.begin() as s:
            if not await self._record(s, ev.id, ORDER_PLACED_SUBJECT):
                return Result(Outcome.ACK, msg_id, duplicate=True)
            opened = await s.execute(
                update(Payment)
                .where(
                    Payment.id == payment.id,
                    Payment.status == PaymentStatus.PENDING,
                    Payment.session_ref.is_(None),
                )
                .values(session_ref=session.ref)
                .returning(Payment.id)
            )
            if opened.first() is None:
                return Result(Outcome.ACK, msg_id, duplicate=True)  # opened by another delivery, or already paid
            self._emit(
                s,
                ACTION_REQUIRED_SUBJECT,
                payment_action_required(payment, session.url, d.hold_expires_at, self._clock()),
            )
        return Result(Outcome.ACK, msg_id)

    async def _expire(self, ev: OrderExpired) -> Result:
        """The order ended unpaid, so its page must stop taking money. If the
        buyer paid first, the payment is settled as a webhook would settle it,
        and orders asks for the refund: the seats are gone."""
        msg_id, order_id = str(ev.id), ev.data.order_id
        async with self._sessions() as s:
            if await self._seen(s, ev.id):
                return Result(Outcome.ACK, msg_id, duplicate=True)
            payment = (await s.execute(select(Payment).where(Payment.order_id == order_id))).scalar_one_or_none()

        # No session yet: its link reached nobody, and _open_session drops it once the payment is not pending.
        view = None
        if payment is not None and payment.status == PaymentStatus.PENDING and payment.session_ref is not None:
            if self._hosted is None:
                raise PoisonMessageError("no hosted payment provider is configured")
            view = await self._hosted.close_session(payment.session_ref)

        paid = False
        async with self._sessions.begin() as s:
            if not await self._record(s, ev.id, ORDER_EXPIRED_SUBJECT):
                return Result(Outcome.ACK, msg_id, duplicate=True)
            if payment is None:
                return Result(Outcome.ACK, msg_id)  # a free order, or a message older than its order's
            locked = await s.get(Payment, payment.id, with_for_update=True)
            if locked is None or locked.status != PaymentStatus.PENDING:
                return Result(Outcome.ACK, msg_id)  # it has already ended, perhaps by its webhook just now
            if view is None and locked.session_ref is not None:
                # Saved while we looked. Raising rolls the inbox row back too, so the next try closes it.
                raise ProviderUnavailableError("the session was opened meanwhile")
            paid = self._end(s, locked, view)
        if paid:
            _tell(payment.id, SettledBy.CLOSE)
        return Result(Outcome.ACK, msg_id)

    async def conclude(self, payment_id: uuid.UUID, view: SessionView) -> bool:
        """Ends a pending payment as the provider says its session ended (see
        checker.py). False when it had already ended."""
        async with self._sessions.begin() as s:
            payment = await s.get(Payment, payment_id, with_for_update=True)
            if payment is None or payment.status != PaymentStatus.PENDING:
                return False
            paid = self._end(s, payment, view)
        if paid:
            _tell(payment_id, SettledBy.CHECK)
        return True

    def _end(self, s: AsyncSession, payment: Payment, view: SessionView | None) -> bool:
        """Called with the pending payment's row locked, once its session can
        no longer be paid (None: it never had one). True when it was paid."""
        if view is not None and view.paid is not None:
            _must_fit(payment, view.paid)
            self._pay(s, payment, view.paid)
            return True
        if view is not None and view.status == SessionStatus.UNKNOWN:
            # psp-sandbox forgets when it restarts. Anywhere else this is the wrong account's key:
            # a webhook that still comes will settle the payment, but someone must look.
            log.error("the provider does not know this payment's session", payment_id=str(payment.id))
        payment.status = PaymentStatus.EXPIRED
        return False

    def _pay(self, s: AsyncSession, payment: Payment, paid: PaidSession) -> None:
        """Called with the payment's row locked."""
        payment.status = PaymentStatus.SUCCEEDED
        payment.session_ref = paid.session_ref
        payment.provider_ref = paid.payment_ref
        self._emit(s, SUCCEEDED_SUBJECT, payment_succeeded(payment, self._clock()))

    async def settle(self, paid: PaidEvent) -> bool:
        """A paid session moves its payment to succeeded, once. An expired one
        too: the provider has the money, and only a payment that succeeded can
        be refunded. False when there was nothing left to do."""
        try:
            payment_id = uuid.UUID(paid.payment_id)
        except ValueError as e:
            raise WebhookMismatchError("the session names no payment") from e
        async with self._sessions.begin() as s:
            # The inbox is keyed by uuid; the provider's event ids are not uuids.
            if not await self._record(s, uuid.uuid5(PAYMENT_NAMESPACE, paid.event_id), f"stripe.{paid.event_type}"):
                return False
            # Raising below rolls the inbox row back too, so the provider's next try is read again.
            payment = await s.get(Payment, payment_id, with_for_update=True)
            if payment is None:
                raise WebhookMismatchError(f"no payment {payment_id}")
            _must_fit(payment, paid)
            if payment.status not in (PaymentStatus.PENDING, PaymentStatus.EXPIRED):
                return False
            self._pay(s, payment, paid)
        _tell(payment_id, SettledBy.WEBHOOK)
        return True

    async def refuse(self, refused: RefusedEvent) -> bool:
        """A refused card is told to whoever counts them, once, and changes
        nothing here: the buyer may try another on the same page. False when it
        had been told."""
        async with self._sessions.begin() as s:
            if not await self._record(
                s, uuid.uuid5(PAYMENT_NAMESPACE, refused.event_id), f"stripe.{refused.event_type}"
            ):
                return False
            payment = await s.get(Payment, refused.payment_id)
            if payment is None:
                raise WebhookMismatchError(f"no payment {refused.payment_id}")
            self._emit(s, ATTEMPT_REFUSED_SUBJECT, payment_attempt_refused(payment, self._clock()))
            return True

    async def _refund(self, ev: RefundRequested) -> Result:
        """Written as refunding before the provider is called, so a webhook
        about the refund always finds a payment that expects it. Only what the
        provider answers moves it on: see _move_refund."""
        msg_id, d = str(ev.id), ev.data
        async with self._sessions.begin() as s:
            if await self._seen(s, ev.id):
                return Result(Outcome.ACK, msg_id, duplicate=True)
            payment = await s.get(Payment, d.payment_id, with_for_update=True)
            if payment is None or payment.order_id != d.order_id:
                raise PoisonMessageError(f"no payment {d.payment_id} for order {d.order_id}")
            if (payment.amount_cents, payment.currency) != (d.amount_cents, d.currency):
                raise PoisonMessageError("refund amount does not match the payment")
            if payment.status in (PaymentStatus.FAILED, PaymentStatus.PENDING, PaymentStatus.EXPIRED):
                raise PoisonMessageError(f"a {payment.status} payment has nothing to refund")
            provider = self._tokens if payment.session_ref is None else self._hosted
            if provider is None:
                raise PoisonMessageError("the provider that took this payment is not configured")
            asked = payment.status == PaymentStatus.REFUNDING and payment.refund_ref is None
            if payment.status != PaymentStatus.SUCCEEDED and not asked:
                # Another message got the provider's answer. A refund that failed is not made
                # again here either: a person does it, at the provider.
                await self._record(s, ev.id, REFUND_REQUESTED_SUBJECT)
                return Result(Outcome.ACK, msg_id, duplicate=True)
            payment.status = PaymentStatus.REFUNDING
            assert payment.provider_ref
            charge_ref = payment.provider_ref

        refund = await provider.refund(
            idempotency_key=f"refund-{d.payment_id}", charge_ref=charge_ref, amount_cents=d.amount_cents
        )

        async with self._sessions.begin() as s:
            if not await self._record(s, ev.id, REFUND_REQUESTED_SUBJECT):
                return Result(Outcome.ACK, msg_id, duplicate=True)
            payment = await s.get_one(Payment, d.payment_id, with_for_update=True)
            moved = self._move_refund(s, payment, refund)
        return Result(Outcome.ACK, msg_id, duplicate=not moved)

    async def follow_event(self, refund: RefundEvent) -> bool:
        """What a verified webhook says about a refund. It names the provider's
        payment and not ours; a refund made from its dashboard has an id we
        have never seen. False when there was nothing left to do."""
        async with self._sessions.begin() as s:
            if not await self._record(s, uuid.uuid5(PAYMENT_NAMESPACE, refund.event_id), f"stripe.{refund.event_type}"):
                return False
            # Raising from here on rolls the inbox row back too, so the provider's next try is read again.
            payment = (
                await s.execute(
                    select(Payment)
                    .where(Payment.provider_ref == refund.payment_ref, Payment.session_ref.is_not(None))
                    .with_for_update()
                )
            ).scalar_one_or_none()
            if payment is None:
                raise WebhookMismatchError("a refund of no payment here")
            if (payment.amount_cents, payment.currency) != (refund.amount_cents, refund.currency):
                raise WebhookMismatchError(f"payment {payment.id} was refunded for another amount")
            return self._move_refund(s, payment, refund)

    async def follow(self, payment_id: uuid.UUID, refund: Refund) -> bool:
        """What the provider answers when the check asks about a refund."""
        async with self._sessions.begin() as s:
            return self._move_refund(s, await s.get_one(Payment, payment_id, with_for_update=True), refund)

    def _move_refund(self, s: AsyncSession, payment: Payment, refund: Refund) -> bool:
        """Called with the payment's row locked. A refund only moves forward,
        waiting to done to failed, so news in any order, or twice, ends the same."""
        if payment.status not in REFUND_STEPS:
            log.error("a refund nobody here asked for", payment_id=str(payment.id), status=payment.status)
            return False
        status = REFUNDED_AS[refund.status]
        if payment.refund_ref == refund.ref:
            if REFUND_STEPS.index(status) <= REFUND_STEPS.index(PaymentStatus(payment.status)):
                return False
        elif payment.refund_ref is not None:
            # Another refund of the same payment: the provider takes one only after the last one failed.
            if status == PaymentStatus.REFUND_FAILED or payment.status == PaymentStatus.REFUNDED:
                return False
            if payment.status == PaymentStatus.REFUNDING:
                raise WebhookMismatchError(f"payment {payment.id} still waits for another refund")
        payment.refund_ref, payment.status, payment.checked_at = refund.ref, status, None
        if status == PaymentStatus.REFUNDED:
            self._emit(s, REFUNDED_SUBJECT, payment_refunded(payment, self._clock()))
        elif status == PaymentStatus.REFUND_FAILED:
            self._emit(s, REFUND_FAILED_SUBJECT, payment_refund_failed(payment, self._clock()))
            log.error("refund failed: a person must make it again", payment_id=str(payment.id))
        return True
