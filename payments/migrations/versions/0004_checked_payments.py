"""when a pending payment was last asked about (F7 slice b)

Revision ID: 0004
Revises: 0003
"""

from collections.abc import Sequence

from alembic import op

revision: str = "0004"
down_revision: str | None = "0003"
branch_labels: str | Sequence[str] | None = None
depends_on: str | Sequence[str] | None = None


def upgrade() -> None:
    op.execute("ALTER TABLE payments ADD COLUMN checked_at timestamptz")
    # Only the payments still waiting on the provider's page: few, however many have ended.
    op.execute(
        """
        CREATE INDEX payments_to_check ON payments ((coalesce(checked_at, created_at)))
            WHERE status = 'pending' AND session_ref IS NOT NULL
        """
    )


def downgrade() -> None:
    op.execute("DROP INDEX payments_to_check")
    op.execute("ALTER TABLE payments DROP COLUMN checked_at")
