"""the provider's payment page on an order (C27, phase 17 task a4)

Revision ID: 0010
Revises: 0009
"""

from collections.abc import Sequence

from alembic import op

revision: str = "0010"
down_revision: str | None = "0009"
branch_labels: str | Sequence[str] | None = None
depends_on: str | Sequence[str] | None = None


def upgrade() -> None:
    # Nullable, so existing rows stay valid (expand-only change).
    op.execute("ALTER TABLE orders ADD COLUMN payment_url text CHECK (payment_url ~ '^https?://')")


def downgrade() -> None:
    op.execute("ALTER TABLE orders DROP COLUMN payment_url")
