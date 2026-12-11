# ADR 0010 — Business accounts, roles and refresh tokens

- Status: accepted; the reuse rule amended by [ADR 0011](0011-a-lost-refresh-answer.md) (2026-12-11)
- Date: 2026-12-09

## Context

TicketStudio's Studio (its F3, this repo's phase 11 "B11") lets a business create venues and events. The system knows two kinds of people:
- buyers, who register themselves;
- one organizer, seeded for local runs, whose role lets anyone holding it create events for everyone.

The organizer role cannot say whose events are whose. Access tokens last 15 minutes and nothing renews them, so a Studio session ends in the middle of editing a seat map (SPEC gap 5). TicketStudio's contracts C8 and C9 fix the shapes both sides agreed on.

## Decision

**Roles.**
- **`buyer`:** self-registration still yields only `buyer`. Roles are never client input.
- **`business`:** a member of one business. The token carries the business in the `business_id` claim.
- **`admin`:** creates businesses. No endpoint grants it; it is seeded (`AUTH_DEV_SEED_ADMIN` locally, a one-off job when deployed).
- **`organizer`:** retired in task a4. The policies that asked for it ask for `business`, and the account Compose seeds as the local organizer (`AUTH_DEV_SEED_ORGANIZER`, name kept) is a member of a sample business.

**Businesses.**
- **Tables:** `businesses` (id, name) and `business_members` (business, user). The member's primary key is the user, so an account belongs to at most one business.
- **One member per business in v1.** The table allows more; inviting a second member is a later story, with email verification.
- **`POST /v1/admin/businesses`** (role `admin`, C8) creates the business and its first member's account in one transaction. A taken email answers 409 `email_taken` and creates nothing.
- **Ownership:** the sidecar forwards the claim as `X-Business-Id`, and drops one a client sends. catalog stores it on each event and lets only members of that business publish (403 otherwise); it never shows it in the API. An event from before businesses stays with the user who created it.
- **Who checks the role:** auth itself. It has no sidecar in front; it verifies the bearer token with its own key set, exactly as a sidecar does with the published JWKS. The gateway routes `/v1/admin` to auth.

**Refresh tokens (C9, task a3).**
- **Issue:** `POST /v1/auth/token` returns a refresh token beside the access token, and starts a family. The first token is 32 random bytes. Only SHA-256 hashes are stored; a high-entropy token needs no slow hash. A token lasts 30 days unused (`AUTH_REFRESH_TTL`).
- **Rotate:** `POST /v1/auth/refresh` spends it and answers a new pair in the same family. The access token is minted from the account as it is now, so a changed role or business shows on the next refresh.
- **The successor is derived, not random:** HMAC-SHA256 of the spent token, keyed by a hash of the signing key under its own label. Only auth can compute it, and nothing but its hash is stored.
- **Reuse:** a spent token presented again within a **5 s grace window** (`AUTH_REFRESH_GRACE`) gets the same successor again, because the derivation is the same. Two requests from one browser can race to spend one token; the second must not log the user out, and the family gains one member, not two. A row lock makes concurrent spends take turns. Later than that, the token is taken as stolen: the whole family is revoked and every token in it refused. (Since [ADR 0011](0011-a-lost-refresh-answer.md), only once its successor has been used; until then it is a lost answer and gets the same successor.)
- **Revoked or expired:** 401 `invalid_refresh`. The client starts a new session.

## Consequences

- **Ownership by business:** catalog and the venue library can check `business_id` against the resource's owner (task a4), instead of the user who created it.
- **Revocation:** access tokens still cannot be revoked; they last 15 minutes. A revoked family stops renewing at once.
- **The grace window:** within 5 s, a thief holding a just-spent token gets the same refresh token as the owner. This is the trade-off accepted for concurrent requests; the family dies on the next late reuse.
- **Key rotation:** the derivation key changes with the signing key. A repeat that straddles a rotation, inside the 5 s window, gets a second successor in the same family instead of the first; both stay valid.
- **Spent and expired rows stay** in `refresh_tokens` until a cleanup job exists; at 30 days a row, the table grows with logins and refreshes.
- **No email verification yet:** an admin types the member's email, so the address is as good as the admin's word.
