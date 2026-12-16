# ADR 0013 — The promotions service: referral codes in Go on PostgreSQL

- Status: accepted (TicketStudio's F5 slice a, decisions confirmed by the owner on 2026-12-14)
- Date: 2026-12-14

## Context

Phase 15 adds referral codes with discounts (TicketStudio's F5, its `SPEC-referrals.md`). A business creates codes for its events. Each code has a label, an optional discount (a fixed amount off each ticket, or a percentage of the order, up to 100%), an optional cap in tickets, and an on/off switch. A buyer reaches an event through `/r/{code}`. Later slices count visits, discount orders and report results per code.

[docs/plan.md](../plan.md) left the language open ("Go or Node, decided in its ADR"). No service owns codes today. `catalog` owns events but not prices at order time, and `orders` owns orders but not who promotes them.

## Decision

**A new service, `promotions`, in Go on its own PostgreSQL database, behind its own auth sidecar,** laid out like `inventory`.

- **Why Go and PostgreSQL.** Codes are relational: a code unique across the platform, an event, a business, a discount, a cap, and later counts of visits and paid orders. They need unique constraints and transactions, not documents. Go reuses what `inventory` and the gateway already have: the sidecar, the JetStream consumer with inbox and dead-letter subject, the Testcontainers harness, the distroless image and [ADR 0012](0012-container-images-smaller-faster-hardened.md)'s build. Node on MongoDB, like `catalog`, would add a second document store for relational data.
- **Codes are unique across the platform** (stored upper case, 4–20 of `A–Z0–9-`). The link `/r/{code}` carries no event, so the code alone must name one. A taken code is 409 `code_taken`.
- **Ownership without a call to catalog.** `promotions` keeps a table of published events and their business, fed by `catalog.event.published` on JetStream through a durable consumer with `DeliverAll`, as `inventory` does. The event names its business in an optional `businessId`, added to v1 and v2 on 2026-12-15 (task a2a); an event without one predates businesses and gets no codes. The sidecar forwards `X-Business-Id` ([ADR 0010](0010-business-accounts-and-refresh-tokens.md)). A code for a draft, an unknown event or another business's event is 404, so one business cannot learn that another's exists. Codes exist on published events only in v1.
- **A discount is frozen once an order used the code** (409 `referral_used`), so results never mix two prices. The label, the cap and on/off always change: lowering the cap or turning a code off stops a leaked one.
- **HTTP (C16):** `GET/POST /v1/business/events/{id}/referrals` and `PATCH /v1/business/events/{id}/referrals/{code}` through the gateway, for business members. The JSON Schemas come from TicketStudio's contract export, as every C file does. The gateway's routes were plain prefixes, and `/v1/business` is catalog's; so a route segment may now be `*`, matching any one segment, and the most specific route wins (most segments, then fewest wildcards). `/v1/business/events/*/referrals` goes to promotions and every other `/v1/business` path still goes to catalog (2026-12-15, task a2c).
- **Later slices:** visits (C17, public and rate-limited), the code on an order (C18) and results (C19) extend this service. When `orders` prices an order with a code (slice c), it asks `promotions` once, with a deadline, and prices without the code on timeout, so a slow `promotions` never blocks a sale.

## Consequences

- One more service, database and sidecar in Compose, CI, `make up` and `scripts/check-images.sh`. On GCP it maps as `inventory` does ([ADR 0009](0009-gcp-cloud-run-and-pubsub.md)).
- Events published before `promotions` first starts reach it by replay from the stream's start.
- A business's code list depends on the event feed: an event published a moment ago may answer 404 until its message arrives, usually within a second (the e2e measures seats visible about 1 s after publish).

## Addendum, 2026-12-15: visits (C17, phase 15 slice b)

- `POST /v1/referrals/{code}/visits` is public (its sidecar's policy says so) and answers where a code leads: its event's id and slug, so TicketStudio's BFF can redirect `/r/{code}` to the event's own address. `promotions` keeps each published event's slug beside its business, from the same `catalog.event.published` message.
- A visit counts once per code, visitor and UTC day (a primary key on the three), and never for a code that is off. The visitor is a SHA-256 of the BFF's random visitor id: `promotions` never sees an IP.
- The gateway gives visits their own rate-limit bucket. Every visit reaches it from the BFF, one address, which is not a trusted proxy, so a burst of links opened would otherwise spend the BFF's write budget for holds and orders. The BFF limits `/r` per visitor itself.
- Events recorded before slugs were kept: the consumer's durable became `promotions-v2`, which reads `CATALOG` from its start and fills their slugs in from the messages the stream still holds (7 days); the former durable is deleted at start. A code of an older event answers 404 to a visit until its event is published again.

## Addendum, 2026-12-15: redemptions (C18, phase 15 slice c, task c2)

- `orders` asks `promotions` what a code gives an order on two internal routes: `POST /internal/referrals/{code}/quote` (read-only, for checkout's quote) and `POST /internal/referrals/{code}/redemptions` (for the order), both with `{eventId, tickets}`, the second also with `{orderId}`. They answer `{code, label, discount, capReached}`, or 404 when the code is unknown, off or another event's, which `orders` ignores. The gateway routes neither path, and the sidecar opens `/internal/referrals` to `role:service` tokens. The sidecar's policy names roles, not clients, so any service token is let in, not only `orders`'s as slice c's decision 3 put it; naming the client would be a sidecar change, a follow-up if a second service ever holds a token.
- A redemption reserves the order's tickets against the code's cap in one transaction that locks the code's row, so two orders racing for the last discounted tickets cannot both get them. The cap is all or nothing: an order whose tickets do not all fit gets no discount (`capReached`). One row per order makes a repeat answer what the first reserved, even if the code was turned off since. The first reservation marks the code used, which freezes its discount (C16).
- A second durable, `promotions-orders`, reads `orders.order.cancelled` and `orders.order.expired` from `ORDERS` (new messages only: nothing was reserved before slice c) and deletes the order's reservation; a paid order keeps it, which slice d counts. Releasing twice is harmless, so it keeps no inbox.

## Addendum, 2026-12-16: orders prices with a code (C18, phase 15 slice c, task c3)

- `orders` calls the two internal routes above through the promotions sidecar with its client_credentials token, one call per quote or order, bounded by `ORDERS_PROMOTIONS_DEADLINE_S` (1 s by default). A 404, a timeout, a 5xx or an answer it cannot read all price the order without the code; with `ORDERS_PROMOTIONS_URL` unset (GCP, where `promotions` is not deployed yet) every code is ignored.
- A third internal route, `POST /internal/referrals/redemptions/{orderId}/release` (204 whether or not there was a reservation), gives a reservation back when `orders` does not place the order after all: the buyer was shown another price (409 `price_changed`), a card is missing (422 `payment_required`), the same Idempotency-Key raced and won, or the redemption's answer never came and it may have reserved. Releasing is best effort: a reservation left behind only narrows the cap.
- A free order (total 0) skips `payments`: `orders` confirms the hold at once and the order is paid with no payment id, publishing `orders.order.paid` without `paymentId`, which v1 now allows for this case only (the owner's decision, 2026-12-16). If the hold lapsed in between, the order expires and `promotions` releases its tickets as for any expired order.

## Addendum, 2026-12-16: results per code (C19, phase 15 slice d, task d2)

- `promotions` counts results from `orders.order.paid`: the `promotions-orders` durable now reads it too (its place in `ORDERS` is kept, so paid orders before slice d are not counted). An order with a `referral` writes one row keyed by its order id (code, tickets, discount), so a redelivered event counts once; one without a code is acked and not recorded. No refunds after paid in v1, so a row is never deleted. A code `promotions` does not know is dead-lettered.
- `GET /v1/business/events/{id}/referrals/results` answers every code of the event, on and off, the newest first, with its visits (C17's rows), paid orders, tickets and discount, and a total row. It is not paged: an event holds at most 100 codes, and the 101st create is 409 `too_many_codes`. Create locks the event's row while it counts its codes, so racing creates cannot pass the cap. The answer carries `Cache-Control: private, no-store`; the gateway routes it with the rest of `/v1/business/events/*/referrals`, and the sidecar already opens that prefix to business members.
- The results name the event's currency, so `promotions` now keeps it from `catalog.event.published` beside the slug. The consumer's durable became `promotions-v3`, which reads `CATALOG` from its start as v2 did for slugs; an event whose message has left the stream (7 days) answers 404 to its results until it is published again.

