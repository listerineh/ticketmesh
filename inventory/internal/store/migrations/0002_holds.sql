-- A hold reserves seats for a buyer for a short time while they pay.
CREATE TABLE holds (
    id              uuid PRIMARY KEY,
    event_id        uuid NOT NULL REFERENCES event_inventory (event_id),
    buyer_id        text NOT NULL,
    seat_ids        text[] NOT NULL CHECK (cardinality(seat_ids) BETWEEN 1 AND 10),
    status          text NOT NULL CHECK (status IN ('held', 'confirmed', 'released', 'expired')),
    expires_at      timestamptz NOT NULL,
    created_at      timestamptz NOT NULL DEFAULT now(),
    -- Idempotency: a retried request (same buyer, same key) returns the same
    -- hold instead of taking more seats. request_hash detects a key reused
    -- for a different request.
    idempotency_key text NOT NULL,
    request_hash    text NOT NULL,
    UNIQUE (buyer_id, idempotency_key)
);

-- The sweeper scans active holds by expiry.
CREATE INDEX holds_active_expiry ON holds (expires_at) WHERE status = 'held';

-- Which hold owns a held seat, and until when. A held seat whose held_until
-- has passed is available again even before the sweeper runs.
ALTER TABLE seats
    ADD COLUMN hold_id    uuid REFERENCES holds (id),
    ADD COLUMN held_until timestamptz,
    ADD CONSTRAINT seats_hold_consistent CHECK (
        (status = 'available' AND hold_id IS NULL AND held_until IS NULL) OR
        (status = 'held' AND hold_id IS NOT NULL AND held_until IS NOT NULL) OR
        (status = 'sold' AND hold_id IS NOT NULL)
    );

CREATE INDEX seats_hold_id ON seats (hold_id) WHERE hold_id IS NOT NULL;
