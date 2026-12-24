# ADR 0015 — The reporting service: a log of messages, and numbers built from it

- Status: accepted (TicketStudio's F6 slice d, decisions confirmed by the owner on 2026-12-22)
- Date: 2026-12-22

## Context

Phase 16 answers three questions no service can answer alone: what the platform earned, by day and by business; how each event sells, per block; and what went wrong (payments refused, refunds not finished, dead letters). `orders` knows the money but not the business or the blocks, `catalog` knows both but not the sales, and `payments` knows the refusals. Asking all three on each page would tie the reports to their availability and add load to the services that sell.

Every fact needed already travels as a message. Two limits shape the design:

- **NATS forgets.** A stream holds a message for 7 days, so numbers built only from the streams could never be built again.
- **Messages arrive more than once, and not always in order** across streams: a refund may be read before its sale.

## Decision

**A new service, `reporting`, in Go on its own PostgreSQL database, behind its own auth sidecar,** laid out like `promotions` ([ADR 0013](0013-promotions-service.md)). It only listens: no service calls it or waits for it, so a stopped `reporting` delays the numbers and stops no sale.

- **It keeps its own log.** The table `messages` holds every message it reads, once, keyed by the message's id. That key is also the inbox: a redelivered message changes nothing. The buyer's id is removed before a message is stored, and a `CHECK` refuses a row that has one.
- **The numbers are a function of the log.** `events`, `event_blocks`, `orders` and `failed_payments` hold nothing the log does not say. A message is logged and counted in one transaction. `reporting rebuild` deletes the numbers and counts the log again, in one transaction too: readers see the old numbers until it commits, and new messages wait for it.
- **The order of arrival does not matter.** An order's row has a time for each thing that happened to it (paid, refund asked, refunded), and each message fills in its own. A refund counts as money only when its sale does: an order charged just as its event was cancelled is paid back without ever having been paid. An event's blocks are read from all its publications in the log, the oldest first, with inventory's rule: a republish adds seats and blocks and never changes a price.
- **It is a tolerant reader.** It checks the envelope and the fields it counts, and ignores the rest. A message it cannot read goes to the dead-letter stream, as in every consumer.
- **What it reads:** `catalog.event.published` (`reporting-catalog`), `orders.order.paid`, `orders.order.refunded` and `orders.refund.requested` (`reporting-orders`), and `payments.payment.failed` (`reporting-payments`; since phase 17 also `payments.payment.refunded`, `payments.payment.refund_failed` and `payments.payment.attempt_refused`). Each durable starts at its stream's beginning, so a first start counts the last 7 days; older sales are not backfilled.
- **It lists the dead letters of every service, and sends one again when an admin asks** (task d4). A fourth durable, `reporting-dead-letters`, reads the `DLQ` stream into the table `dead_letters`: the subject, the consumer, the error and the ids the message names, never its body, which may name a buyer. A retry reads the message from the stream by its sequence and publishes it, byte for byte, to its own subject. The letter's mark, its audit row and the publish are one transaction with the publish last: a failed publish writes nothing, and a failed commit may send twice, which every consumer's inbox absorbs. Two admins at once take turns, and the second gets a 409.
- **A message counts its own retries.** A retry adds the header `Ticketmesh-Retries`, and every consumer already copies a message's headers to its dead letter, so no other service changed. A retry reaches every consumer of the subject, not only the one that failed: the problems list shows the last letter of each message and consumer, so one retry leaves no stale rows behind.
- **The letters are not part of the numbers.** The log does not hold them, so a rebuild leaves them alone. A letter leaves the list after 14 days, when the stream drops its message. The audit rows stay.
- **It answers with ids.** No message carries the name of an event, a block or a business, so its answers (C26) do not either. TicketStudio's BFF reads the names from the services that own them.
- **Reads add up the orders each time,** in one read-only snapshot, so a report never mixes two moments. There are no daily totals to keep right; a range is at most 366 days. A sold seat's block is the one that lists the seat, because a block's id may hold dashes too.

## Alternatives

- **Queries on `orders`, joined by the BFF.** No new service, but reports would run on the database that sells, and `orders` knows neither blocks nor businesses.
- **Counters that each message increments.** Smaller and faster to read, but a counter cannot be checked: nothing says which messages it holds, and a bug in one leaves no way back.
- **Keeping the streams for ever and replaying them.** Pub/Sub, the bus on GCP, keeps messages for days, and buyers' ids would stay in the history.

- **Keeping a dead letter's body in the database.** A retry would not depend on the stream, but the buyer's id would be kept in one more place.
- **Sending a retry only to the consumer that failed.** Each consumer would need a subject of its own to listen on. The inbox already makes the wider send harmless.

## Consequences

- One more service, database and sidecar in Compose and CI, and a ninth image.
- The gateway routes to it since d3, so its `/readyz`, which asks every upstream, answers 503 while `reporting` is down. Sales go on: the gateway's health check is `/healthz`, and each upstream has its own breaker.
- The log grows with sales and is never trimmed. A row is a few hundred bytes to a few kilobytes (a published event carries its layout). Trimming it, if it ever matters, means giving up rebuilds beyond that date.
- The numbers run behind the sales by the outbox relay plus one transaction. The target is 5 s at p95 on the local stack, measured by `e2e/reports_test.go` since task d3: 552 ms on 2026-12-22.
- On GCP it scales to zero, with its database on the shared Postgres VM, so it is expected to add no fixed cost. Its Pub/Sub route is not built yet: it comes with `promotions`' own, before the first deploy.
