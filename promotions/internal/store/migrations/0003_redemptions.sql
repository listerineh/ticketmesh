-- Discounted tickets an order reserved against its code's cap (C18, phase 15
-- slice c, decision 3). One row per order, so a redemption is idempotent; it
-- is deleted when the order is cancelled or expires, and kept when it is paid.
CREATE TABLE referral_redemptions (
    order_id   uuid PRIMARY KEY,
    code       text COLLATE "C" NOT NULL REFERENCES referrals (code),
    tickets    int NOT NULL CHECK (tickets BETWEEN 1 AND 100),
    created_at timestamptz NOT NULL
);

-- What is left of a code's cap: the sum of its reservations.
CREATE INDEX referral_redemptions_by_code ON referral_redemptions (code);
