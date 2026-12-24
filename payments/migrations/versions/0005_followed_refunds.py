"""a refund is followed until the provider gave the money back (F7 slice c)

Revision ID: 0005
Revises: 0004
"""

from collections.abc import Sequence

from alembic import op

revision: str = "0005"
down_revision: str | None = "0004"
branch_labels: str | Sequence[str] | None = None
depends_on: str | Sequence[str] | None = None


def upgrade() -> None:
    op.execute(
        """
        ALTER TABLE payments
            ADD COLUMN refund_ref text,
            DROP CONSTRAINT payments_status_check,
            ADD CONSTRAINT payments_status_check
                CHECK (status IN ('pending', 'succeeded', 'failed', 'expired',
                                  'refunding', 'refunded', 'refund_failed'))
        """
    )
    # A refund's webhook names the provider's payment, not ours.
    op.execute("CREATE INDEX payments_provider_ref ON payments (provider_ref) WHERE session_ref IS NOT NULL")
    # Only the refunds the provider still holds: few, however many are done.
    op.execute(
        """
        CREATE INDEX payments_refunds_to_check ON payments ((coalesce(checked_at, updated_at)))
            WHERE status = 'refunding' AND refund_ref IS NOT NULL AND session_ref IS NOT NULL
        """
    )


def downgrade() -> None:
    # Fails while a refund waits or has failed, on purpose: the old code does not know those statuses.
    op.execute("DROP INDEX payments_refunds_to_check")
    op.execute("DROP INDEX payments_provider_ref")
    op.execute(
        """
        ALTER TABLE payments
            DROP COLUMN refund_ref,
            DROP CONSTRAINT payments_status_check,
            ADD CONSTRAINT payments_status_check
                CHECK (status IN ('pending', 'succeeded', 'failed', 'expired', 'refunded'))
        """
    )
