"""an order's price with a referral code (C18, phase 15 slice c)

Revision ID: 0007
Revises: 0006
"""

from collections.abc import Sequence

from alembic import op

revision: str = "0007"
down_revision: str | None = "0006"
branch_labels: str | Sequence[str] | None = None
depends_on: str | Sequence[str] | None = None


def upgrade() -> None:
    op.execute(
        "ALTER TABLE orders "
        "ADD COLUMN subtotal_cents bigint CHECK (subtotal_cents >= 0), "
        "ADD COLUMN discount_cents bigint CHECK (discount_cents >= 0 AND discount_cents <= subtotal_cents), "
        "ADD COLUMN referral_code text CHECK (referral_code ~ '^[A-Z0-9-]{4,20}$'), "
        "ADD COLUMN referral_label text"
    )
    # A free order (total 0) is paid with no payment: only it may be paid
    # without a payment id. Money moved for every other paid, refunding or
    # refunded order, so they still name their payment.
    op.execute("ALTER TABLE orders DROP CONSTRAINT orders_paid_has_payment")
    op.execute(
        "ALTER TABLE orders ADD CONSTRAINT orders_paid_has_payment CHECK ("
        "status NOT IN ('paid', 'refunding', 'refunded') OR payment_id IS NOT NULL "
        "OR (status = 'paid' AND total_cents = 0))"
    )


def downgrade() -> None:
    # Free orders would break the stricter rule: they are refused here.
    op.execute("ALTER TABLE orders DROP CONSTRAINT orders_paid_has_payment")
    op.execute(
        "ALTER TABLE orders ADD CONSTRAINT orders_paid_has_payment "
        "CHECK (status NOT IN ('paid', 'refunding', 'refunded') OR payment_id IS NOT NULL)"
    )
    op.execute(
        "ALTER TABLE orders DROP COLUMN referral_label, DROP COLUMN referral_code, "
        "DROP COLUMN discount_cents, DROP COLUMN subtotal_cents"
    )
