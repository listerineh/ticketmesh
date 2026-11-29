CREATE TABLE users (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    email         text NOT NULL CHECK (length(email) <= 254),
    password_hash text NOT NULL,
    roles         text[] NOT NULL DEFAULT '{buyer}',
    created_at    timestamptz NOT NULL DEFAULT now()
);

-- One account per address regardless of case: Ana@x.com and ana@x.com collide.
CREATE UNIQUE INDEX users_email_lower ON users (lower(email));
