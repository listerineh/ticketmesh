# ADR 0011 — A lost refresh answer is not a stolen token

- Status: accepted
- Date: 2026-12-11
- Amends: [ADR 0010](0010-business-accounts-and-refresh-tokens.md), the reuse rule of C9

## Context

ADR 0010 revokes a refresh token's whole family when a spent token comes back after the 5 s grace window, taking it as stolen. TicketStudio's e2e found a case where it is not (2026-12-10, its lapse suite, 1 run in 20):

1. The browser leaves a page while one of that page's requests is still in flight.
2. TicketStudio's server, which renews the session before each request, spends the refresh token for that request and sets the successor's cookie on its answer.
3. The browser drops that answer, so the cookie never arrives.
4. Seconds later its next request carries the spent token, past the grace window, and the user is logged out.

TicketStudio first fixed this in its own server: for 30 s it remembered which token replaced each one it spent. That memory belongs to one process. On Vercel, each function instance has its own, so the fix depends on which instance the browser's next request reaches. The one place every instance asks is auth.

## Decision

After the grace window, a spent token is still a repeat **while its successor has never been used**: auth answers the same successor again (it is derived from the spent token, so nothing new is stored), with an access token minted from the account as it is now. Once the successor has been used, the spent token can only be a copy: the family is revoked as before.

- The successor's row is locked with the spent one's, so a spend of the successor and a late repeat of its parent take turns.
- If the successor is not found (the derivation key changed with a signing-key rotation since), the late repeat is treated as a copy, as before.
- Nothing changes inside the grace window or for unknown, expired or revoked tokens. The contract's shapes do not change; C9's words do.

## Consequences

- **A lost answer no longer logs anyone out**, however long the browser takes to come back, up to the token's 30-day expiry.
- **Theft is detected later.** A thief holding a spent token whose successor is unused (the owner closed the browser right after a refresh) gets the owner's successor, and the two share the family until one of them refreshes again; that next refresh makes the other's token a copy and revokes the family. Under ADR 0010 the thief's late use revoked it at once. The trade is accepted: a refresh token lives only in an httpOnly cookie, so stealing a spent one already takes the same access as stealing the current one.
- TicketStudio keeps its in-process guards (one trade per token, the 30 s successor) as a first line that saves a round trip; they are no longer needed for correctness.
