"""pending payments and the provider's session (C27)

Revision ID: 0002
Revises: 0001
"""

from collections.abc import Sequence

from alembic import op

revision: str = "0002"
down_revision: str | None = "0001"
branch_labels: str | Sequence[str] | None = None
depends_on: str | Sequence[str] | None = None


def upgrade() -> None:
    op.execute(
        """
        ALTER TABLE payments
            DROP CONSTRAINT payments_status_check,
            ADD CONSTRAINT payments_status_check
                CHECK (status IN ('pending', 'succeeded', 'failed', 'refunded')),
            -- The provider's checkout session; null for a payment by test token.
            ADD COLUMN session_ref text CONSTRAINT payments_session_ref UNIQUE
        """
    )


def downgrade() -> None:
    # Fails while a payment is pending, on purpose: the old code cannot settle it.
    op.execute(
        """
        ALTER TABLE payments
            DROP COLUMN session_ref,
            DROP CONSTRAINT payments_status_check,
            ADD CONSTRAINT payments_status_check CHECK (status IN ('succeeded', 'failed', 'refunded'))
        """
    )
