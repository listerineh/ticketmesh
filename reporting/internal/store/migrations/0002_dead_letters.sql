-- What the DLQ stream holds, one row per message a consumer gave up on (ADR 0015). The body stays
-- in the stream, since it may name a buyer: a retry reads it there, by its sequence. Not part of
-- the numbers, so a rebuild leaves these tables alone.
CREATE TABLE dead_letters (
    -- Made from the sequence and the time, so reading the stream again adds nothing.
    id         uuid PRIMARY KEY,
    sequence   bigint NOT NULL,
    at         timestamptz NOT NULL,
    -- The message's own id, when it could be read.
    message_id text,
    subject    text NOT NULL,
    consumer   text NOT NULL,
    error      text NOT NULL,
    order_id   uuid,
    event_id   uuid,
    retries    int NOT NULL,
    retried_at timestamptz
);
CREATE INDEX dead_letters_newest ON dead_letters (at DESC, id DESC);
CREATE INDEX dead_letters_by_message ON dead_letters (message_id, consumer);

-- The audit log of retries (C24): append-only, written with the retry. It outlives its letter.
CREATE TABLE retries (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    at          timestamptz NOT NULL DEFAULT now(),
    actor_id    text NOT NULL,
    actor_email text NOT NULL,
    letter_id   uuid NOT NULL,
    subject     text NOT NULL,
    consumer    text NOT NULL,
    order_id    uuid,
    event_id    uuid,
    reason      text NOT NULL
);
CREATE INDEX retries_newest ON retries (at DESC, id DESC);
