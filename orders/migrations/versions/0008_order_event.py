"""an order keeps its event (phase 13 task b5a)

Revision ID: 0008
Revises: 0007
"""

from collections.abc import Sequence

from alembic import op

revision: str = "0008"
down_revision: str | None = "0007"
branch_labels: str | Sequence[str] | None = None
depends_on: str | Sequence[str] | None = None


def upgrade() -> None:
    # {name, startsAt, venue: {name, city}} from catalog at placement; null
    # when catalog did not answer in time, and on every earlier order.
    op.execute(
        "ALTER TABLE orders ADD COLUMN event jsonb "
        "CHECK (event IS NULL OR (jsonb_typeof(event) = 'object' AND event ? 'name' AND event ? 'startsAt'))"
    )


def downgrade() -> None:
    op.execute("ALTER TABLE orders DROP COLUMN event")
