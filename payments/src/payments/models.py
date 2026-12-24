"""SQLAlchemy 2 typed models. The schema itself is owned by Alembic
(migrations/); these classes map onto it."""

import uuid
from datetime import datetime
from enum import StrEnum
from typing import Any

from sqlalchemy import BigInteger, DateTime, Index, Text, func, text
from sqlalchemy.dialects.postgresql import JSONB
from sqlalchemy.orm import DeclarativeBase, Mapped, mapped_column


class Base(DeclarativeBase):
    pass


class PaymentStatus(StrEnum):
    PENDING = "pending"  # the buyer is, or will be, on the provider's page
    SUCCEEDED = "succeeded"
    FAILED = "failed"  # terminal: declined or no usable token
    EXPIRED = "expired"  # nobody paid and the page is closed; if money still arrives, the money wins
    REFUNDING = "refunding"  # asked for; the provider may hold it for days
    REFUNDED = "refunded"  # the provider says the money went back
    REFUND_FAILED = "refund_failed"  # the money came back to us: a person refunds it at the provider


class Payment(Base):
    __tablename__ = "payments"

    id: Mapped[uuid.UUID] = mapped_column(primary_key=True)
    # One payment per order, whatever the redeliveries: the idempotency anchor.
    order_id: Mapped[uuid.UUID] = mapped_column(unique=True)
    buyer_id: Mapped[str] = mapped_column(Text)
    amount_cents: Mapped[int] = mapped_column(BigInteger)
    currency: Mapped[str] = mapped_column(Text)
    status: Mapped[str] = mapped_column(Text)
    failure_reason: Mapped[str | None] = mapped_column(Text)
    # The charge to refund: the token charge's id, or the payment behind a paid session.
    provider_ref: Mapped[str | None] = mapped_column(Text)
    # The provider's checkout session (C27); null for a payment by test token.
    session_ref: Mapped[str | None] = mapped_column(Text, unique=True)
    # The provider's refund, once it answered; a new one takes its place if it fails.
    refund_ref: Mapped[str | None] = mapped_column(Text)
    # When the check last asked the provider about it (checker.py); null until it does,
    # and again when there is a refund to ask about.
    checked_at: Mapped[datetime | None] = mapped_column(DateTime(timezone=True))
    created_at: Mapped[datetime] = mapped_column(DateTime(timezone=True), server_default=func.now())
    updated_at: Mapped[datetime] = mapped_column(
        DateTime(timezone=True), server_default=func.now(), onupdate=func.now()
    )


class InboxMessage(Base):
    """Every consumed message id, so a redelivery has no second effect."""

    __tablename__ = "inbox"

    message_id: Mapped[uuid.UUID] = mapped_column(primary_key=True)  # CloudEvents id
    subject: Mapped[str] = mapped_column(Text)
    processed_at: Mapped[datetime] = mapped_column(DateTime(timezone=True), server_default=func.now())


class OutboxMessage(Base):
    """Transactional outbox: written in the same transaction as the payment
    change, published to NATS afterwards by the relay."""

    __tablename__ = "outbox"
    __table_args__ = (Index("outbox_unpublished", "created_at", postgresql_where=text("published_at IS NULL")),)

    id: Mapped[uuid.UUID] = mapped_column(primary_key=True)  # = CloudEvents id = Nats-Msg-Id
    subject: Mapped[str] = mapped_column(Text)
    payload: Mapped[dict[str, Any]] = mapped_column(JSONB)
    traceparent: Mapped[str | None] = mapped_column(Text)
    created_at: Mapped[datetime] = mapped_column(DateTime(timezone=True), server_default=func.now())
    published_at: Mapped[datetime | None] = mapped_column(DateTime(timezone=True))
