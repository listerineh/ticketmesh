"""a payment nobody made ends as expired (F7 slice b)

Revision ID: 0003
Revises: 0002
"""

from collections.abc import Sequence

from alembic import op

revision: str = "0003"
down_revision: str | None = "0002"
branch_labels: str | Sequence[str] | None = None
depends_on: str | Sequence[str] | None = None


def upgrade() -> None:
    op.execute(
        """
        ALTER TABLE payments
            DROP CONSTRAINT payments_status_check,
            ADD CONSTRAINT payments_status_check
                CHECK (status IN ('pending', 'succeeded', 'failed', 'expired', 'refunded'))
        """
    )


def downgrade() -> None:
    # Fails while a payment is expired, on purpose: the old code does not know the status.
    op.execute(
        """
        ALTER TABLE payments
            DROP CONSTRAINT payments_status_check,
            ADD CONSTRAINT payments_status_check
                CHECK (status IN ('pending', 'succeeded', 'failed', 'refunded'))
        """
    )
