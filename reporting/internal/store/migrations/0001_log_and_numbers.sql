-- The log (ADR 0015, decision 2): every message reporting read, once, without the buyer's id.
-- NATS forgets a message after 7 days; this table does not, so the numbers below can always be
-- built again from it (`reporting rebuild`).
CREATE TABLE messages (
    id          uuid PRIMARY KEY,
    type        text NOT NULL,
    -- The envelope's subject: the event of a catalog message, the order of any other.
    subject     uuid NOT NULL,
    at          timestamptz NOT NULL,
    data        jsonb NOT NULL CHECK (NOT data ? 'buyerId'),
    received_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX messages_by_subject ON messages (subject, type, at, id);
CREATE INDEX messages_by_time ON messages (at);

-- The numbers: everything below holds only what the log says, and may be deleted and rebuilt.

-- A published event: its owner (NULL for one made before businesses) and its money.
CREATE TABLE events (
    event_id     uuid PRIMARY KEY,
    business_id  text,
    currency     text NOT NULL,
    published_at timestamptz NOT NULL
);

-- Its blocks, as inventory sells them: a republish only adds seats and blocks, and a block keeps
-- its first price (inventory never changes a seat that exists).
CREATE TABLE event_blocks (
    event_id    uuid NOT NULL,
    block_id    text NOT NULL,
    position    int NOT NULL,
    kind        text NOT NULL CHECK (kind IN ('seated', 'standing')),
    price_cents bigint NOT NULL,
    capacity    int NOT NULL,
    -- A seated block's seat ids, which say which block a sold seat is in; empty for a standing one.
    seats       text[] NOT NULL,
    PRIMARY KEY (event_id, block_id)
);

-- One row per order that was paid or whose refund was asked for. Each message fills its own part,
-- so they may arrive in any order; a refund counts as money only when paid_at is set.
CREATE TABLE orders (
    order_id         uuid PRIMARY KEY,
    event_id         uuid,
    currency         text NOT NULL,
    total_cents      bigint NOT NULL,
    tickets          int NOT NULL DEFAULT 0,
    seat_ids         text[] NOT NULL DEFAULT '{}',
    zone_ids         text[] NOT NULL DEFAULT '{}',
    zone_quantities  int[] NOT NULL DEFAULT '{}',
    paid_at          timestamptz,
    refund_asked_at  timestamptz,
    refund_cause     text,
    refunded_at      timestamptz
);
CREATE INDEX orders_by_event ON orders (event_id);
CREATE INDEX orders_by_paid ON orders (paid_at);
CREATE INDEX orders_by_refunded ON orders (refunded_at);
CREATE INDEX orders_unfinished ON orders (refund_asked_at) WHERE refunded_at IS NULL;

CREATE TABLE failed_payments (
    payment_id uuid PRIMARY KEY,
    at         timestamptz NOT NULL,
    reason     text NOT NULL
);
CREATE INDEX failed_payments_by_time ON failed_payments (at);
