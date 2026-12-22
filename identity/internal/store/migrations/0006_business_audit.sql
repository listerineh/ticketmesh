-- The audit log of the businesses admins create (C24, F6 slice d): append-only, a row in the same
-- transaction as its business. No foreign key, as it outlives what it names. Businesses made
-- before this have no row: nobody recorded who made them.
CREATE TABLE business_audit (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    at            timestamptz NOT NULL DEFAULT now(),
    actor_id      text NOT NULL,
    actor_email   text NOT NULL,
    business_id   uuid NOT NULL,
    business_name text NOT NULL
);
CREATE INDEX business_audit_newest ON business_audit (at DESC, id DESC);
