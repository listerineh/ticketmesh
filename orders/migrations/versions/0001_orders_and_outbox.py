"""orders and outbox

Revision ID: 0001
Revises:
"""

from collections.abc import Sequence

from alembic import op

revision: str = "0001"
down_revision: str | None = None
branch_labels: str | Sequence[str] | None = None
depends_on: str | Sequence[str] | None = None


def upgrade() -> None:
    op.execute(
        """
        CREATE TABLE orders (
            id                uuid PRIMARY KEY,
            buyer_id          text NOT NULL,
            idempotency_key   text NOT NULL,
            request_hash      text NOT NULL,
            event_id          uuid NOT NULL,
            seat_ids          text[] NOT NULL CHECK (cardinality(seat_ids) BETWEEN 1 AND 10),
            status            text NOT NULL CHECK (status IN ('pending', 'awaiting_payment', 'rejected')),
            hold_id           uuid,
            total_cents       bigint CHECK (total_cents >= 0),
            currency          text,
            hold_expires_at   timestamptz,
            rejection_reason  text,
            unavailable_seats text[],
            created_at        timestamptz NOT NULL DEFAULT now(),
            updated_at        timestamptz NOT NULL DEFAULT now(),
            -- Idempotency: one order per (buyer, key), whatever the retries.
            CONSTRAINT orders_buyer_idempotency_key UNIQUE (buyer_id, idempotency_key),
            -- An order awaiting payment always knows its hold and price.
            CONSTRAINT orders_awaiting_payment_complete CHECK (
                status <> 'awaiting_payment'
                OR (hold_id IS NOT NULL AND total_cents IS NOT NULL AND currency IS NOT NULL AND hold_expires_at IS NOT NULL)
            )
        )
        """
    )
    op.execute(
        """
        CREATE TABLE outbox (
            id           uuid PRIMARY KEY,
            subject      text NOT NULL,
            payload      jsonb NOT NULL,
            traceparent  text,
            created_at   timestamptz NOT NULL DEFAULT now(),
            published_at timestamptz
        )
        """
    )
    # The relay only ever scans unpublished rows.
    op.execute("CREATE INDEX outbox_unpublished ON outbox (created_at) WHERE published_at IS NULL")


def downgrade() -> None:
    op.execute("DROP TABLE outbox")
    op.execute("DROP TABLE orders")
