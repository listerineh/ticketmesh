"""standing places in orders (slice d, d4)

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
    # The places an order took in standing zones, copied from its hold:
    # [{"zoneId", "quantity", "priceCents"}]. An order of places only has no
    # seats, so seat_ids may now be empty.
    op.execute("ALTER TABLE orders ADD COLUMN zones jsonb NOT NULL DEFAULT '[]'::jsonb")
    op.execute("ALTER TABLE orders DROP CONSTRAINT orders_seat_ids_check")
    op.execute("ALTER TABLE orders ADD CONSTRAINT orders_seat_ids_check CHECK (cardinality(seat_ids) <= 10)")


def downgrade() -> None:
    op.execute("ALTER TABLE orders DROP CONSTRAINT orders_seat_ids_check")
    op.execute("ALTER TABLE orders ADD CONSTRAINT orders_seat_ids_check CHECK (cardinality(seat_ids) BETWEEN 1 AND 10)")
    op.execute("ALTER TABLE orders DROP COLUMN zones")
