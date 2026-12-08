-- Standing places in holds (slice d, C4). A hold takes seats, places in
-- standing zones, or both: a zone-only hold has no seats.
ALTER TABLE holds DROP CONSTRAINT holds_seat_ids_check;
ALTER TABLE holds ADD CONSTRAINT holds_seat_ids_check CHECK (cardinality(seat_ids) <= 10);

-- The places a hold took from each zone, at the zone's price then. The
-- zone's `available` counter is what guards capacity; these rows say what to
-- give back on release or expiry, and what a confirmed hold sold.
CREATE TABLE hold_zones (
    hold_id     uuid NOT NULL REFERENCES holds (id),
    event_id    uuid NOT NULL,
    zone_id     text NOT NULL,
    quantity    int  NOT NULL CHECK (quantity BETWEEN 1 AND 10),
    price_cents int  NOT NULL CHECK (price_cents >= 0),
    PRIMARY KEY (hold_id, zone_id),
    FOREIGN KEY (event_id, zone_id) REFERENCES zones (event_id, zone_id)
);
