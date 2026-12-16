-- Phase 15 slice (d), C19: results per code.

-- The event's currency, from catalog.event.published, so the results name
-- the currency of their discounts. NULL for an event recorded before this
-- migration whose message has left the stream; its results answer 404.
ALTER TABLE published_events
    ADD COLUMN currency text CHECK (currency IS NULL OR currency ~ '^[A-Z]{3}$');

-- One row per paid order that carried a code, from orders.order.paid
-- (decision 1): the order id is the key, so a redelivered event counts once.
-- No refunds after paid in v1, so a row is never deleted.
CREATE TABLE referral_orders (
    order_id       uuid PRIMARY KEY,
    code           text COLLATE "C" NOT NULL REFERENCES referrals (code),
    tickets        int NOT NULL CHECK (tickets BETWEEN 1 AND 20),
    discount_cents bigint NOT NULL CHECK (discount_cents >= 0),
    paid_at        timestamptz NOT NULL
);

CREATE INDEX referral_orders_by_code ON referral_orders (code);
