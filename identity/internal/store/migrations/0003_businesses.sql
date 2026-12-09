-- Business accounts (ADR 0010). A member belongs to at most one business:
-- the user is the primary key. v1 has one member per business.
CREATE TABLE businesses (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    name       text NOT NULL CHECK (length(name) BETWEEN 1 AND 120),
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE business_members (
    user_id     uuid PRIMARY KEY REFERENCES users (id) ON DELETE CASCADE,
    business_id uuid NOT NULL REFERENCES businesses (id) ON DELETE CASCADE,
    created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX business_members_business ON business_members (business_id);
