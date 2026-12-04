"""order from the buyer's own hold (C5)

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
    op.execute("ALTER TABLE orders ADD COLUMN from_hold boolean NOT NULL DEFAULT false")
    # One order at a time pays a hold: a second card waits for the first to
    # settle (or be declined). Concurrent attempts meet here, in the database.
    op.execute(
        "CREATE UNIQUE INDEX orders_one_open_order_per_hold ON orders (hold_id) "
        "WHERE status IN ('pending', 'awaiting_payment')"
    )


def downgrade() -> None:
    op.execute("DROP INDEX orders_one_open_order_per_hold")
    op.execute("ALTER TABLE orders DROP COLUMN from_hold")
