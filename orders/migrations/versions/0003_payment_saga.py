"""payment saga: new statuses, payment link, inbox

Revision ID: 0003
Revises: 0002
"""

from collections.abc import Sequence

from alembic import op

revision: str = "0003"
down_revision: str | None = "0002"
branch_labels: str | Sequence[str] | None = None
depends_on: str | Sequence[str] | None = None

STATUSES = "'pending', 'awaiting_payment', 'rejected', 'paid', 'cancelled', 'expired', 'refunding', 'refunded'"


def upgrade() -> None:
    op.execute("ALTER TABLE orders ADD COLUMN payment_id uuid")
    op.execute("ALTER TABLE orders ADD COLUMN cancellation_reason text")
    # 0001 declared the status CHECK inline, so Postgres named it orders_status_check.
    op.execute("ALTER TABLE orders DROP CONSTRAINT orders_status_check")
    op.execute(f"ALTER TABLE orders ADD CONSTRAINT orders_status_check CHECK (status IN ({STATUSES}))")
    # Money moved for these orders: they must say which payment.
    op.execute(
        "ALTER TABLE orders ADD CONSTRAINT orders_paid_has_payment "
        "CHECK (status NOT IN ('paid', 'refunding', 'refunded') OR payment_id IS NOT NULL)"
    )
    # The expiry sweeper scans only orders still waiting for their payment.
    op.execute(
        "CREATE INDEX orders_awaiting_payment_expiry ON orders (hold_expires_at) WHERE status = 'awaiting_payment'"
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


def downgrade() -> None:
    op.execute("DROP TABLE inbox")
    op.execute("DROP INDEX orders_awaiting_payment_expiry")
    op.execute("ALTER TABLE orders DROP CONSTRAINT orders_paid_has_payment")
    op.execute("ALTER TABLE orders DROP CONSTRAINT orders_status_check")
    op.execute(
        "ALTER TABLE orders ADD CONSTRAINT orders_status_check CHECK (status IN ('pending', 'awaiting_payment', 'rejected'))"
    )
    op.execute("ALTER TABLE orders DROP COLUMN cancellation_reason")
    op.execute("ALTER TABLE orders DROP COLUMN payment_id")
