"""payment token on orders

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
    # Nullable, so existing rows stay valid (expand-only change).
    op.execute("ALTER TABLE orders ADD COLUMN payment_token text CHECK (payment_token ~ '^tok_[a-z0-9_]{1,32}$')")


def downgrade() -> None:
    op.execute("ALTER TABLE orders DROP COLUMN payment_token")
