"""SQLAlchemy 2 typed models. The schema itself is owned by Alembic
(migrations/); these classes map onto it."""

import uuid
from datetime import datetime
from enum import StrEnum
from typing import Any

from sqlalchemy import BigInteger, Boolean, DateTime, Index, Text, UniqueConstraint, func, text
from sqlalchemy.dialects.postgresql import ARRAY, JSONB
from sqlalchemy.orm import DeclarativeBase, Mapped, mapped_column


class Base(DeclarativeBase):
    pass


class OrderStatus(StrEnum):
    # Created, seats not yet held. A crash here is recovered by the client
    # retrying with the same Idempotency-Key.
    PENDING = "pending"
    # Seats held in inventory; waiting for payments to report.
    AWAITING_PAYMENT = "awaiting_payment"
    # Seats unavailable or event not on sale. Terminal.
    REJECTED = "rejected"
    # Payment succeeded and inventory sold the seats. Terminal, unless the
    # event is cancelled: then REFUNDING, or REFUNDED at once if it was free.
    PAID = "paid"
    # Payment failed. Terminal. The hold was released, unless the order came
    # from the buyer's own hold: that one stays theirs to pay with another card.
    CANCELLED = "cancelled"
    # Nobody paid before the hold lapsed or the event was cancelled; the hold
    # was released. Terminal, unless a late payment succeeds: then the order goes to REFUNDING.
    EXPIRED = "expired"
    # Money was taken, but the seats are gone or the event was cancelled:
    # waiting for payments' refund.
    REFUNDING = "refunding"
    # The money went back. Terminal.
    REFUNDED = "refunded"


class RefundCause(StrEnum):
    HOLD_LAPSED = "hold_lapsed"  # paid, but the seats were already gone
    EVENT_CANCELLED = "event_cancelled"  # an admin cancelled the event (C23)


class Order(Base):
    __tablename__ = "orders"
    __table_args__ = (UniqueConstraint("buyer_id", "idempotency_key", name="orders_buyer_idempotency_key"),)

    id: Mapped[uuid.UUID] = mapped_column(primary_key=True, default=uuid.uuid4)
    buyer_id: Mapped[str] = mapped_column(Text)
    idempotency_key: Mapped[str] = mapped_column(Text)
    request_hash: Mapped[str] = mapped_column(Text)
    event_id: Mapped[uuid.UUID]
    seat_ids: Mapped[list[str]] = mapped_column(ARRAY(Text))
    status: Mapped[str] = mapped_column(Text, default=OrderStatus.PENDING)
    hold_id: Mapped[uuid.UUID | None]
    total_cents: Mapped[int | None] = mapped_column(BigInteger)
    currency: Mapped[str | None] = mapped_column(Text)
    hold_expires_at: Mapped[datetime | None] = mapped_column(DateTime(timezone=True))
    rejection_reason: Mapped[str | None] = mapped_column(Text)
    unavailable_seats: Mapped[list[str] | None] = mapped_column(ARRAY(Text))
    # Client-side provider token (never a card number). Optional: without one
    # the payment is refused as invalid_token.
    payment_token: Mapped[str | None] = mapped_column(Text)
    # The provider's page where the buyer pays (C27), from payments. Whoever holds
    # the link can pay: only its buyer reads it, while the order waits, and it
    # is never logged.
    payment_url: Mapped[str | None] = mapped_column(Text)
    # Set once payments reports on this order (paid, refunding, refunded).
    payment_id: Mapped[uuid.UUID | None]
    # Why a payment failed (declined, invalid_token) for CANCELLED orders.
    cancellation_reason: Mapped[str | None] = mapped_column(Text)
    # Why the money goes back (C25), on refunding and refunded orders only; the
    # message is the admin's reason on a cancelled event.
    refund_cause: Mapped[str | None] = mapped_column(Text)
    refund_message: Mapped[str | None] = mapped_column(Text)
    refund_requested_at: Mapped[datetime | None] = mapped_column(DateTime(timezone=True))
    # Placed from the buyer's own hold (C5) rather than holding seats itself.
    # A failed payment then leaves the hold to the buyer, who may try another
    # card before it lapses.
    from_hold: Mapped[bool] = mapped_column(Boolean, server_default=text("false"), default=False)
    # Places in standing zones, copied from the hold: [{"zoneId", "quantity",
    # "priceCents"}]. An order of places only has no seats.
    zones: Mapped[list[dict[str, Any]]] = mapped_column(JSONB, server_default=text("'[]'::jsonb"), default=list)
    # The price frozen at placement (C18): the hold's subtotal and the referral
    # code's discount; total_cents is what is paid. Null before slice c and
    # on orders for seats, which take no code.
    subtotal_cents: Mapped[int | None] = mapped_column(BigInteger)
    discount_cents: Mapped[int | None] = mapped_column(BigInteger)
    # The code that brought the order, discounted or not, and its label then.
    referral_code: Mapped[str | None] = mapped_column(Text)
    referral_label: Mapped[str | None] = mapped_column(Text)
    # The event as it was at placement, from catalog (b5a): {name, startsAt,
    # venue: {name, city}}. Null when catalog did not answer, and before b5a.
    # none_as_null: no snapshot is SQL NULL, not the JSON value null (the CHECK wants an object).
    event: Mapped[dict[str, Any] | None] = mapped_column(JSONB(none_as_null=True))
    created_at: Mapped[datetime] = mapped_column(DateTime(timezone=True), server_default=func.now())
    updated_at: Mapped[datetime] = mapped_column(
        DateTime(timezone=True), server_default=func.now(), onupdate=func.now()
    )

    def payment_page(self, now: datetime) -> str | None:
        """The link, while the buyer can still use it: the order waits and its hold has not lapsed."""
        if self.status != OrderStatus.AWAITING_PAYMENT or self.hold_expires_at is None or self.hold_expires_at <= now:
            return None
        return self.payment_url


class CancelledEvent(Base):
    """An event an admin cancelled (catalog.event.cancelled): paid orders are refunded, waiting ones expire."""

    __tablename__ = "cancelled_events"

    event_id: Mapped[uuid.UUID] = mapped_column(primary_key=True)
    reason: Mapped[str] = mapped_column(Text)
    cancelled_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))
    created_at: Mapped[datetime] = mapped_column(DateTime(timezone=True), server_default=func.now())


class InboxMessage(Base):
    """Every consumed message id, so a redelivery has no second effect."""

    __tablename__ = "inbox"

    message_id: Mapped[uuid.UUID] = mapped_column(primary_key=True)  # CloudEvents id
    subject: Mapped[str] = mapped_column(Text)
    processed_at: Mapped[datetime] = mapped_column(DateTime(timezone=True), server_default=func.now())


class OutboxMessage(Base):
    """Transactional outbox: written in the same transaction as the order
    change, published to NATS afterwards by the relay."""

    __tablename__ = "outbox"
    __table_args__ = (Index("outbox_unpublished", "created_at", postgresql_where=text("published_at IS NULL")),)

    id: Mapped[uuid.UUID] = mapped_column(primary_key=True)  # = CloudEvents id = Nats-Msg-Id
    subject: Mapped[str] = mapped_column(Text)
    payload: Mapped[dict[str, Any]] = mapped_column(JSONB)
    traceparent: Mapped[str | None] = mapped_column(Text)
    created_at: Mapped[datetime] = mapped_column(DateTime(timezone=True), server_default=func.now())
    published_at: Mapped[datetime | None] = mapped_column(DateTime(timezone=True))
