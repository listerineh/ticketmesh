"""payments, inbox and outbox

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
        CREATE TABLE payments (
            id             uuid PRIMARY KEY,
            order_id       uuid NOT NULL,
            buyer_id       text NOT NULL,
            amount_cents   bigint NOT NULL CHECK (amount_cents >= 0),
            currency       text NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
            status         text NOT NULL CHECK (status IN ('succeeded', 'failed', 'refunded')),
            failure_reason text,
            provider_ref   text,
            created_at     timestamptz NOT NULL DEFAULT now(),
            updated_at     timestamptz NOT NULL DEFAULT now(),
            -- One payment per order: redeliveries and duplicate events cannot charge twice.
            CONSTRAINT payments_order_id UNIQUE (order_id),
            CONSTRAINT payments_failed_has_reason CHECK ((status = 'failed') = (failure_reason IS NOT NULL))
        )
        """
    )
    op.execute(
        """
        CREATE TABLE inbox (
            message_id   uuid PRIMARY KEY,
            subject      text NOT NULL,
            processed_at timestamptz NOT NULL DEFAULT now()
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
    op.execute("DROP TABLE inbox")
    op.execute("DROP TABLE payments")
