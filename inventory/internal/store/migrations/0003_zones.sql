-- Standing zones (layout v2, phase 12): places sold by quantity. `available`
-- is the counter a hold takes from with one conditional UPDATE (slice d).
CREATE TABLE zones (
    event_id    uuid NOT NULL REFERENCES event_inventory (event_id),
    zone_id     text NOT NULL,
    price_cents int  NOT NULL CHECK (price_cents >= 0),
    capacity    int  NOT NULL CHECK (capacity > 0),
    available   int  NOT NULL CHECK (available >= 0 AND available <= capacity),
    PRIMARY KEY (event_id, zone_id)
);
