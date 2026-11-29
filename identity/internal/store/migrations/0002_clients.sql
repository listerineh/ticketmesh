-- OAuth 2.0 confidential clients (services) for the client_credentials grant.
-- The secret is stored as an argon2id hash, like user passwords.
CREATE TABLE clients (
    id          text PRIMARY KEY CHECK (id ~ '^[a-z][a-z0-9-]{1,63}$'),
    secret_hash text NOT NULL,
    roles       text[] NOT NULL DEFAULT '{service}',
    created_at  timestamptz NOT NULL DEFAULT now()
);
