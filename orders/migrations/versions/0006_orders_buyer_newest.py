"""the buyer's orders, newest first (slice e, e2)

Revision ID: 0006
Revises: 0005
"""

from collections.abc import Sequence

from alembic import op

revision: str = "0006"
down_revision: str | None = "0005"
branch_labels: str | Sequence[str] | None = None
depends_on: str | Sequence[str] | None = None


def upgrade() -> None:
    # GET /v1/orders (C6): one buyer's orders by (created_at, id) descending,
    # keyset-paged. The index walks in that order and stops after a page.
    op.execute("CREATE INDEX IF NOT EXISTS orders_buyer_newest ON orders (buyer_id, created_at DESC, id DESC)")


def downgrade() -> None:
    op.execute("DROP INDEX IF EXISTS orders_buyer_newest")
