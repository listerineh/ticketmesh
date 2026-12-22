# Contracts

The source of truth for messages between services. Producers and consumers each run contract tests against these files:
- the producer validates what it emits;
- the consumer decodes the shared example and validates its own fixtures.

| Subject | Schema | Producer | Consumers |
|---|---|---|---|
| `catalog.event.published` | [`events/catalog.event.published.v1.schema.json`](events/catalog.event.published.v1.schema.json), [v2](events/catalog.event.published.v2.schema.json) (both with an optional `businessId` since phase 15) | catalog | inventory; promotions from phase 15 (task a2b); reporting (the event's business, currency and blocks, phase 16) |
| `catalog.event.unpublished` | [`events/catalog.event.unpublished.v1.schema.json`](events/catalog.event.unpublished.v1.schema.json) | catalog (C22, phase 13 slice (b) task b3) | inventory |
| `catalog.event.cancelled` | [`events/catalog.event.cancelled.v1.schema.json`](events/catalog.event.cancelled.v1.schema.json) | catalog (C23, phase 13 slice (c) task c2) | inventory, orders (refunds the event's paid orders, task c4) |
| `orders.order.placed` | [`events/orders.order.placed.v1.schema.json`](events/orders.order.placed.v1.schema.json) | orders | payments |
| `orders.order.paid` | [`events/orders.order.paid.v1.schema.json`](events/orders.order.paid.v1.schema.json) | orders | notifier; promotions from phase 15 slice d (counts each order with a code once toward its results, C19); since phase 15 it carries an optional `referral` (code, discount, tickets), and `paymentId` is absent on a free order; reporting (phase 16) |
| `orders.order.cancelled` | [`events/orders.order.cancelled.v1.schema.json`](events/orders.order.cancelled.v1.schema.json) | orders | notifier, promotions (gives a code's reserved tickets back) |
| `orders.order.expired` | [`events/orders.order.expired.v1.schema.json`](events/orders.order.expired.v1.schema.json) | orders | notifier, promotions (the same) |
| `orders.order.refunded` | [`events/orders.order.refunded.v1.schema.json`](events/orders.order.refunded.v1.schema.json) | orders | notifier; since phase 13 it carries an optional `refund`, the cause and the admin's reason (C25), and `paymentId` is absent on a free order (task c4); reporting (phase 16) |
| `orders.refund.requested` | [`events/orders.refund.requested.v1.schema.json`](events/orders.refund.requested.v1.schema.json) | orders | payments; since phase 13 the reason is `hold_lapsed` or `event_cancelled`; reporting (phase 16) |
| `payments.payment.succeeded` | [`events/payments.payment.succeeded.v1.schema.json`](events/payments.payment.succeeded.v1.schema.json) | payments | orders |
| `payments.payment.failed` | [`events/payments.payment.failed.v1.schema.json`](events/payments.payment.failed.v1.schema.json) | payments | orders, reporting (phase 16) |
| `payments.payment.refunded` | [`events/payments.payment.refunded.v1.schema.json`](events/payments.payment.refunded.v1.schema.json) | payments | orders |
| `inventory.availability.changed` | [`events/inventory.availability.changed.v1.schema.json`](events/inventory.availability.changed.v1.schema.json) | inventory | notifier (public channel per event, C3) |

## HTTP and WebSocket: what TicketStudio reads

[`http/`](http/) holds the answers and socket messages [TicketStudio](https://github.com/listerineh/ticketstudio) reads, as JSON Schema (draft 2020-12) with an example each. They are consumer-driven: TicketStudio exports them from the zod schemas its BFF and browser parse (`npm run contracts:export -- ../ticketmesh/contracts/http`), and commits the same files in its own `contracts/http/`. Each schema's description names the routes that send it.

| Contract | Schema | Sent by | Checked here |
|---|---|---|---|
| platform, C9 | [`auth.registered`](http/auth.registered.v1.schema.json), [`auth.token`](http/auth.token.v1.schema.json) | auth (the refresh token from phase 11, task a3; a lost answer, ADR 0011) | e2e |
| C8 | [`admin.business`](http/admin.business.v1.schema.json) | auth (phase 11, task a2) | e2e |
| C20 | [`admin.business-page`](http/admin.business-page.v1.schema.json) | auth (every business, newest first; phase 13 with TicketStudio F6, task a2; `ids=` for the businesses of one page of events, slice (b) task b2) | e2e |
| C21 | [`admin.event-page`](http/admin.event-page.v1.schema.json), [`admin.event`](http/admin.event.v1.schema.json) | catalog (every event for admins, by date, latest first, filtered by status, business and name; one by id; phase 13, slice (b) task b2) | `catalog/test/admin-list.test.ts`, e2e |
| C22 | [`admin.unpublish`](http/admin.unpublish.v1.schema.json) (request body; the answer is `admin.event`) | catalog (an admin takes a published event off sale: draft again, audit row and `catalog.event.unpublished` in one transaction; phase 13, slice (b) task b3) | `catalog/test/unpublish.test.ts`, e2e |
| C23 | [`admin.cancel`](http/admin.cancel.v1.schema.json) (request body; the answer is `admin.event` with `cancellation`), [`admin.event-refunds`](http/admin.event-refunds.v1.schema.json) | catalog (an admin cancels an event for good: status, audit row and `catalog.event.cancelled` in one transaction; phase 13, slice (c) task c2); orders (how many paid orders the event has and how many are refunded, task c4) | `catalog/test/cancel.test.ts`, `orders/tests/test_http_contract.py`, e2e |
| C24 | [`admin.audit-page`](http/admin.audit-page.v2.schema.json) (v2 adds the action `event.cancelled`; [v1](http/admin.audit-page.v1.schema.json) is superseded and no longer sent) | catalog (the audit log, newest first, by event or business; tasks b3 and c2) | `catalog/test/unpublish.test.ts`, `catalog/test/cancel.test.ts`, e2e |
| C24 | [`admin.audit-business-page`](http/admin.audit-business-page.v1.schema.json) | auth (who created each business, newest first; phase 13, built with TicketStudio F6 slice (d), task d4) | e2e (`problems_test.go`) |
| C24 | [`admin.audit-retry-page`](http/admin.audit-retry-page.v1.schema.json) | reporting (the dead letters admins sent again, newest first; task d4) | `reporting/internal/api/problems_test.go`, e2e |
| C1, C7 | [`catalog.event`](http/catalog.event.v1.schema.json), [`catalog.event-page`](http/catalog.event-page.v1.schema.json) | catalog | `catalog/test/http-contract.test.ts`, e2e |
| C12, C13 | [`catalog.event-page`](http/catalog.event-page.v1.schema.json) by `city` and `from`, [`catalog.city-list`](http/catalog.city-list.v1.schema.json) | catalog (lists by city, phase 14 with TicketStudio F4 slice a) | `catalog/test/http-contract.test.ts`, e2e |
| C14 | [`catalog.event-near-page`](http/catalog.event-near-page.v1.schema.json) | catalog (events near a point, phase 14 with TicketStudio F4 slice c): schema and mock 2026-12-14 (c1), catalog 2026-12-14 (c2) | `catalog/test/http-contract.test.ts`, e2e |
| C10 | [`catalog.venue`](http/catalog.venue.v1.schema.json), [`catalog.venue-page`](http/catalog.venue-page.v1.schema.json) | catalog (a business's venue library, phase 12) | `catalog/test/http-contract.test.ts`, e2e |
| C15 | `venue.coordinates` (optional) in [`catalog.event`](http/catalog.event.v1.schema.json), [`catalog.event-page`](http/catalog.event-page.v1.schema.json), [`catalog.event-draft`](http/catalog.event-draft.v1.schema.json) and the business event pages; `center` (optional) in [`catalog.city-list`](http/catalog.city-list.v1.schema.json) | catalog (a pin on events, phase 14 with TicketStudio F4 slice b): schema and mock 2026-12-14, catalog 2026-12-14 (b2) | `catalog/test/http-contract.test.ts`, e2e |
| C11 | [`catalog.event-draft`](http/catalog.event-draft.v1.schema.json), [`catalog.business-event-page`](http/catalog.business-event-page.v2.schema.json) (v2; [v1](http/catalog.business-event-page.v1.schema.json) is superseded and no longer sent), [`error.event-incomplete`](http/error.event-incomplete.v1.schema.json) | catalog (drafts, a business's events, publish) | the same |
| C16 | [`promotions.referral`](http/promotions.referral.v1.schema.json), [`promotions.referral-page`](http/promotions.referral-page.v1.schema.json) | promotions (a business's referral codes, phase 15 with TicketStudio F5 slice a): schema and mock 2026-12-14 (a1), service 2026-12-15 (a2b, a2c) | e2e |
| C17 | [`promotions.visit`](http/promotions.visit.v1.schema.json), [`promotions.visit-result`](http/promotions.visit-result.v1.schema.json) | promotions (a referral link opened, public, phase 15 with TicketStudio F5 slice b): schema and mock 2026-12-15 (b1), service 2026-12-15 (b2) | e2e |
| C18 | [`orders.order-from-hold`](http/orders.order-from-hold.v1.schema.json), [`orders.quote-request`](http/orders.quote-request.v1.schema.json), [`orders.quote`](http/orders.quote.v1.schema.json), [`error.price-changed`](http/error.price-changed.v1.schema.json); optional `subtotalCents`, `discountCents` and `referral` on [`orders.order`](http/orders.order.v1.schema.json) | orders, which asks promotions (an order priced with a referral code, phase 15 with TicketStudio F5 slice c): schema and mock 2026-12-15 (c1), service 2026-12-16 (c3) | `orders/tests/test_http_contract.py`, e2e |
| C19 | [`promotions.referral-results`](http/promotions.referral-results.v1.schema.json); 409 `too_many_codes` on C16's create (at most 100 codes per event) | promotions (results per referral code, phase 15 with TicketStudio F5 slice d): schema and mock 2026-12-16 (d1), service 2026-12-16 (d2) | e2e |
| C26 | [`admin.revenue`](http/admin.revenue.v1.schema.json), [`reporting.event-sales`](http/reporting.event-sales.v1.schema.json) | reporting (the platform's revenue by day or business for admins, an event's sales per block for its business; phase 16 with TicketStudio F6 slice (d), task d3). | `reporting/internal/api/api_test.go`, e2e (`reports_test.go`) |
| C26 | [`admin.problem-page`](http/admin.problem-page.v1.schema.json), [`admin.problem-retry`](http/admin.problem-retry.v1.schema.json) (request), [`admin.audit-retry`](http/admin.audit-retry.v1.schema.json) (its answer) | reporting (what went wrong, and sending a dead letter again; task d4) | `reporting/internal/api/problems_test.go`, e2e (`problems_test.go`) |
| C2 | [`inventory.availability`](http/inventory.availability.v1.schema.json), [`inventory.seats`](http/inventory.seats.v1.schema.json) | inventory | `inventory/internal/api/contract_test.go`, e2e |
| C4, C6 | [`inventory.hold`](http/inventory.hold.v1.schema.json), [`inventory.active-holds`](http/inventory.active-holds.v1.schema.json) | inventory | the same |
| C5, C6 | [`orders.order`](http/orders.order.v1.schema.json), [`orders.order-page`](http/orders.order-page.v1.schema.json); since phase 13 (b5a) an order carries an optional `event`, its event as it was when placed, or null | orders | `orders/tests/test_http_contract.py`, e2e (`unpublish_test.go`) |
| platform | [`notifications.list`](http/notifications.list.v1.schema.json), [`notifications.ws-ticket`](http/notifications.ws-ticket.v1.schema.json), [`notifications.order-channel-message`](http/notifications.order-channel-message.v1.schema.json) | notifier | `notifier/test/http-contract.test.ts`, e2e |
| C3 | [`notifications.event-channel-message`](http/notifications.event-channel-message.v1.schema.json) | notifier (from `inventory.availability.changed`) | the same |
| platform, C4 | [`error`](http/error.v1.schema.json); its `details` by code: [`error.seats-unavailable`](http/error.seats-unavailable.v1.schema.json), [`error.zone-unavailable`](http/error.zone-unavailable.v1.schema.json), [`error.limit-exceeded`](http/error.limit-exceeded.v1.schema.json) | every service, the gateway | every test above |

- **Each service checks its own answers** in its HTTP tests, with fakes filled the way its store fills them.
- **The Go e2e checks the real answers:** every JSON answer through the gateway and every message on both sockets is validated, and a whole run fails if any of these files was never met.
- **Schemas allow fields TicketStudio does not read.** A v1 file may gain an optional field; anything else is a v2 file served beside v1. CI holds this: [`tools/http-compat.mjs`](tools/http-compat.mjs) compares every v1 file with the target branch on a pull request, and with the commit before the push on `main`; prose (`title`, `description`, `examples`) may change freely, and the options of a `oneOf` are compared one by one by the same rule. A later version is `<name>.v2.schema.json` beside v1 (`catalog.business-event-page` since F3 slice d); checks name it `<name>.v2`, and a version a newer one supersedes is no longer sent, so the e2e need not meet it. A push that repairs a v1 file broken by the push before it fails this check once, because it compares against the broken commit; the next push compares against the repaired one.
- **A change starts in TicketStudio:** change the zod schema, export, and commit the files in both repos. TicketStudio's tests fail when its copy differs from its schemas, and its mock is checked against the same files.

## Events and gRPC

gRPC: [`proto/ticketmesh/inventory/v1/inventory.proto`](proto/ticketmesh/inventory/v1/inventory.proto) is served by inventory and called by orders. `buf lint` and `buf breaking` guard it.

## Rules

- **The envelope is CloudEvents 1.0 in structured JSON mode.** `id` is unique per occurrence. It is also the NATS `Nats-Msg-Id`, used for publisher dedup, and the consumer's inbox key, used for effect dedup.
- **Trace context travels in transport headers** (`traceparent`), never in the body.
- **Versions are immutable.** A backward-compatible change, meaning a new optional field, edits `v1`. Anything else (a removed or renamed field, a stricter rule) is a new `v2` file, and producers emit both until every consumer has moved. A looser rule on a field consumers read (for example `seatIds` allowed empty, phase 12) edits `v1` only once every consumer accepts it: the consumers change first, or in the same commit when they all live in this repo.
- **Consumers reject what they cannot trust.** A message that fails validation is poison: it goes to the dead-letter subject and is never retried.
