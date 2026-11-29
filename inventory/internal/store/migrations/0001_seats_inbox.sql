-- One row per published event: the seat map has been materialised.
CREATE TABLE event_inventory (
    event_id        uuid PRIMARY KEY,
    capacity        int NOT NULL CHECK (capacity > 0),
    currency        char(3) NOT NULL,
    starts_at       timestamptz NOT NULL,
    materialized_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE seats (
    event_id    uuid NOT NULL REFERENCES event_inventory (event_id),
    seat_id     text NOT NULL,
    section_id  text NOT NULL,
    row_label   text NOT NULL,
    seat_number int  NOT NULL,
    price_cents int  NOT NULL CHECK (price_cents >= 0),
    status      text NOT NULL DEFAULT 'available' CHECK (status IN ('available', 'held', 'sold')),
    PRIMARY KEY (event_id, seat_id)
);

-- Inbox: the ids of messages whose effects are committed. Inserting the id in
-- the same transaction as the effect makes redelivery harmless.
CREATE TABLE inbox (
    consumer    text NOT NULL,
    message_id  text NOT NULL,
    received_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (consumer, message_id)
);
