# ADR 0010 — Business accounts, roles and refresh tokens

- Status: accepted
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
- **`organizer`:** stays until phase 11's policies (task a4) move to `business` and `admin`, then it is retired.

**Businesses.**
- **Tables:** `businesses` (id, name) and `business_members` (business, user). The member's primary key is the user, so an account belongs to at most one business.
- **One member per business in v1.** The table allows more; inviting a second member is a later story, with email verification.
- **`POST /v1/admin/businesses`** (role `admin`, C8) creates the business and its first member's account in one transaction. A taken email answers 409 `email_taken` and creates nothing.
- **Who checks the role:** auth itself. It has no sidecar in front; it verifies the bearer token with its own key set, exactly as a sidecar does with the published JWKS. The gateway routes `/v1/admin` to auth.

**Refresh tokens (C9, task a3).**
- **Issue:** `POST /v1/auth/token` returns a refresh token beside the access token. It is 32 random bytes, stored only as a SHA-256 hash; a high-entropy token needs no slow hash. It lasts 30 days.
- **Rotate:** `POST /v1/auth/refresh` spends it and answers a new pair in the same family.
- **Reuse:** a spent token presented again within a **5 s grace window** gets the same answer again. Two requests from one browser can race to spend one token, and the second must not log the user out. Later than that, the token is taken as stolen: the whole family is revoked and every token in it refused.
- **Revoked or expired:** 401 `invalid_refresh`. The client starts a new session.

## Consequences

- **Ownership by business:** catalog and the venue library can check `business_id` against the resource's owner (task a4), instead of the user who created it.
- **Revocation:** access tokens still cannot be revoked; they last 15 minutes. A revoked family stops renewing at once.
- **The grace window:** within 5 s, a thief holding a just-spent token gets the same pair as the owner. This is the trade-off accepted for concurrent requests; the family dies on the next late reuse.
- **No email verification yet:** an admin types the member's email, so the address is as good as the admin's word.
