-- What the provider says of an order's refund (phase 17). It may fail after it was made, and then a
-- person makes another, so each column keeps the last time.
ALTER TABLE orders ADD COLUMN refund_failed_at timestamptz, ADD COLUMN refund_made_at timestamptz;
CREATE INDEX orders_refund_failed ON orders (refund_failed_at) WHERE refund_failed_at IS NOT NULL;

-- Cards refused on the provider's page. A buyer may be refused many times on one payment, so they
-- are kept by message and not by payment, as failed_payments are.
CREATE TABLE refused_attempts (
    message_id uuid PRIMARY KEY,
    at         timestamptz NOT NULL,
    reason     text NOT NULL
);
CREATE INDEX refused_attempts_by_time ON refused_attempts (at);
