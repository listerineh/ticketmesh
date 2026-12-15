-- One row per published event a business owns, from catalog.event.published
-- (ADR 0013). A code may only point at an event here, and a caller may only
-- touch codes of its own business's events.
CREATE TABLE published_events (
    event_id    uuid PRIMARY KEY,
    business_id text NOT NULL CHECK (char_length(business_id) BETWEEN 1 AND 128),
    recorded_at timestamptz NOT NULL DEFAULT now()
);

-- Referral codes (C16). A code is unique across the platform; the "C"
-- collation keeps its order byte-wise, as the cursor expects.
CREATE TABLE referrals (
    code                  text COLLATE "C" PRIMARY KEY CHECK (code ~ '^[A-Z0-9-]{4,20}$'),
    event_id              uuid NOT NULL REFERENCES published_events (event_id),
    label                 text NOT NULL CHECK (char_length(label) BETWEEN 1 AND 80),
    discount_kind         text CHECK (discount_kind IN ('fixed', 'percent')),
    discount_amount_cents int CHECK (discount_amount_cents >= 1),
    discount_percent      int CHECK (discount_percent BETWEEN 1 AND 100),
    max_tickets           int CHECK (max_tickets >= 1),
    active                boolean NOT NULL DEFAULT true,
    -- Set by the first order that uses the code (slice c); its discount then no longer changes.
    used                  boolean NOT NULL DEFAULT false,
    created_at            timestamptz NOT NULL,
    updated_at            timestamptz NOT NULL,
    CHECK (
        (discount_kind IS NULL AND discount_amount_cents IS NULL AND discount_percent IS NULL)
        OR (discount_kind = 'fixed' AND discount_amount_cents IS NOT NULL AND discount_percent IS NULL)
        OR (discount_kind = 'percent' AND discount_percent IS NOT NULL AND discount_amount_cents IS NULL)
    )
);

-- An event's codes, the newest first (the list's order and cursor).
CREATE INDEX referrals_by_event ON referrals (event_id, created_at DESC, code DESC);
