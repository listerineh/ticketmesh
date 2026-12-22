"""refunds for a cancelled event (C23, C25, phase 13 task c4)

Revision ID: 0009
Revises: 0008
"""

from collections.abc import Sequence

from alembic import op

revision: str = "0009"
down_revision: str | None = "0008"
branch_labels: str | Sequence[str] | None = None
depends_on: str | Sequence[str] | None = None

PAID_HAS_PAYMENT = (
    "ALTER TABLE orders ADD CONSTRAINT orders_paid_has_payment CHECK ("
    "status NOT IN ('paid', 'refunding', 'refunded') OR payment_id IS NOT NULL OR ({free}))"
)


def upgrade() -> None:
    # The events catalog cancelled, with the admin's reason: the refund worker
    # joins the paid orders to it, pass after pass.
    op.execute(
        """
        CREATE TABLE cancelled_events (
            event_id      uuid PRIMARY KEY,
            reason        text NOT NULL CHECK (char_length(reason) BETWEEN 1 AND 500),
            cancelled_at  timestamptz NOT NULL,
            created_at    timestamptz NOT NULL DEFAULT now()
        )
        """
    )
    op.execute(
        "ALTER TABLE orders "
        "ADD COLUMN refund_cause text CHECK (refund_cause IN ('event_cancelled', 'hold_lapsed')), "
        "ADD COLUMN refund_message text CHECK (char_length(refund_message) BETWEEN 1 AND 500), "
        "ADD COLUMN refund_requested_at timestamptz"
    )
    # Until now a lapsed hold was the only cause.
    op.execute("UPDATE orders SET refund_cause = 'hold_lapsed' WHERE status IN ('refunding', 'refunded')")
    op.execute(
        "ALTER TABLE orders ADD CONSTRAINT orders_refund_has_cause "
        "CHECK ((status IN ('refunding', 'refunded')) = (refund_cause IS NOT NULL))"
    )
    # A free order has no payment to give back, so it is refunded without one.
    op.execute("ALTER TABLE orders DROP CONSTRAINT orders_paid_has_payment")
    op.execute(PAID_HAS_PAYMENT.format(free="status IN ('paid', 'refunded') AND total_cents = 0"))
    # The worker's paid orders of an event, and the counts of C23.
    op.execute(
        "CREATE INDEX orders_event_settled ON orders (event_id, status) "
        "WHERE status IN ('paid', 'refunding', 'refunded')"
    )


def downgrade() -> None:
    # Refunded free orders would break the stricter rule: they are refused here.
    op.execute("DROP INDEX orders_event_settled")
    op.execute("ALTER TABLE orders DROP CONSTRAINT orders_paid_has_payment")
    op.execute(PAID_HAS_PAYMENT.format(free="status = 'paid' AND total_cents = 0"))
    op.execute("ALTER TABLE orders DROP CONSTRAINT orders_refund_has_cause")
    op.execute(
        "ALTER TABLE orders DROP COLUMN refund_requested_at, DROP COLUMN refund_message, DROP COLUMN refund_cause"
    )
    op.execute("DROP TABLE cancelled_events")
