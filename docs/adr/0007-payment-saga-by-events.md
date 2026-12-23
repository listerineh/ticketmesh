# ADR 0007 — The payment saga runs on events, with orders as the owner of the order state

- Status: accepted
- Date: 2026-11-29

## Context

An order spans three services that cannot share a transaction:

- **inventory** owns the seats (held → sold, or back to available);
- **payments** owns the money (charged, failed, refunded);
- **orders** owns the order the buyer sees.

Each step can fail on its own, be retried, or be delivered twice. The invariants are:

1. A seat is never sold twice (ADR 0005 already guarantees this in inventory).
2. A buyer is never charged without either getting the seats or getting the money back.
3. Every effect happens once, whatever the redeliveries.

Payment needs a provider. A real PSP would bring keys, webhooks and costs; the spec asks for $0. So the provider is simulated, and the outcome comes from a **client-side token**, the way PSP test tokens work:

| `paymentToken` | Outcome |
|---|---|
| `tok_ok` | approved |
| `tok_declined` | declined |
| `tok_flaky` | transient failure on attempts 1 and 2, then approved |
| missing or anything else | declined as `invalid_token` |

The order API accepts only `^tok_[a-z0-9_]{1,32}$`, so a card number can never be sent or stored.

## Decision

**Choreography over NATS, with orders deciding the order state.** No central orchestrator process:

```
orders  --orders.order.placed------------>  payments   charge (idempotent by order id)
orders  <-payments.payment.succeeded/failed  payments
orders  --ConfirmHold / ReleaseHold (gRPC)->  inventory
orders  --orders.refund.requested-------->  payments   only if the seats were lost
orders  <-payments.payment.refunded---------  payments
```

Order states: `awaiting_payment` → `paid` | `cancelled` | `expired` | `refunding` → `refunded`.

**Every consumer follows one recipe** (the same one inventory uses since phase 4):

- durable pull consumer, explicit ack, MaxDeliver 5, backoff 1 / 5 / 15 / 30 s;
- poison messages, and the fifth failed delivery, are copied to `dlq.<durable>.<subject>` and terminated;
- an **inbox** table keyed by the CloudEvents id;
- the state change and any outgoing event are committed together through the **outbox**.

**payments:** the provider is called **outside** the transaction (it is slow and remote), with the order id as its idempotency key. Then one transaction writes the inbox row, the payment (`UNIQUE(order_id)`, id derived from the order id with `uuid5`) and the outbox event. A retry never charges twice: the payment row exists, or the provider returns its first answer for the same key.

**orders:** each payment event is one transaction that **holds the order row lock while it calls inventory**, bounded by the 2 s gRPC deadline. The inbox row, the status change and any refund request commit together, or all of it rolls back and the redelivery starts from scratch. The expiry sweeper takes orders with `SKIP LOCKED`, so it can never expire an order whose payment is being applied.

**Inventory is the source of truth for the seats.** An order is `paid` only if `ConfirmHold` says the seats are ours. `ConfirmHold` is not idempotent: a second call on a confirmed hold fails exactly like a lapsed one (`FAILED_PRECONDITION`). So on that error orders asks `GetHold`. `CONFIRMED` means an earlier attempt of ours succeeded; `EXPIRED` or `RELEASED` means the seats are gone.

**Compensation:** when money was taken for seats that are gone (the hold lapsed, or the order already expired), orders moves to `refunding` and emits `orders.refund.requested`. payments refunds through the provider, idempotent by payment id, and reports `payments.payment.refunded`.

**Expiry:** a sweeper expires `awaiting_payment` orders past `hold_expires_at` plus a grace period (5 s, for clock skew with inventory) and releases their holds. Releasing is a courtesy: inventory frees lapsed holds by itself. A payment that succeeds after expiry is refunded.

*Update (phase 17, 2026-12-23): `payments` consumes `orders.order.expired` too, to close the provider's page ([ADR 0016](0016-one-provider-adapter-and-a-stand-in.md)).*

## Alternatives considered

- **A central orchestrator service** (Temporal, or a hand-written saga runner). It gives one place to read the flow, but it is one more stateful component to run and to pay for. With three participants and one compensation, choreography plus the state machine in orders stays readable.
- **Two-phase commit across the databases.** Not available across Postgres instances on managed services, and it would couple the availability of all three.
- **Orders calls payments synchronously.** It is simpler to read, but a slow provider would hold the buyer's HTTP request and the order would depend on payments being up at checkout time.
- **Releasing the row lock before the gRPC call** (optimistic `UPDATE … WHERE status = 'awaiting_payment'` afterwards). It holds no lock across the network, but then the sweeper and a confirming payment can interleave, so you need a second compensation path for "confirmed, then expired". A lock bounded by the deadline is simpler to reason about.

## Consequences

- The proof is in tests, recorded in `verified-facts.md`:
  - 50 concurrent deliveries of one `orders.order.placed` → 1 payment and 1 event;
  - 20 concurrent deliveries of one `payments.payment.succeeded` → 1 `ConfirmHold`;
  - inventory down → nothing written, and the redelivery completes;
  - while `ConfirmHold` is in flight, the sweeper skips that order;
  - e2e through the real stack: `tok_ok` → `paid`, `tok_declined` and no token → `cancelled` with the seats free again, `tok_flaky` → `paid` after two redeliveries;
  - one Jaeger trace crosses gateway → orders → inventory gRPC → NATS → payments → NATS → orders.
- **Readiness is not coupled to start order.** A consumer counts as running while it waits for a peer's stream, so orders is ready before payments exists and the other way round.
- **Not covered end to end:** expiry and the refund of a lapsed hold. The hold TTL in Compose is 10 minutes, so these paths are proved by integration tests against real Postgres, not by e2e.
- **Debt: duplicated Python.** orders and payments each carry their own copy of the consumer runner, the outbox relay, the telemetry setup and the migration environment (about 400 lines). Two services do not yet justify a shared package with its own versioning. If a third Python service appears, extract `ticketmesh-py-common` (a uv workspace member) with the consumer, the relay and their tests, and delete the copies.
- **Cost:** payments adds one small Postgres database and one container. On GCP that is one more Cloud SQL database on the shared instance and one Cloud Run service with no minimum instances. This is to be checked in phase 9, together with the Cloud SQL alternatives. *Update (phase 9, [ADR 0009](0009-gcp-cloud-run-and-pubsub.md)): there is no Cloud SQL; payments' database lives on the shared Postgres VM, and payments gets a sidecar on GCP because Pub/Sub pushes to it.*
- *Update (phase 15, 2026-12-16, [ADR 0013](0013-promotions-service.md)): an order whose total is 0 after a referral discount skips the saga. orders confirms its hold over gRPC in the request and publishes `orders.order.paid` with no `paymentId` (optional in v1 since then; migration 0007 lets only a paid order of 0 have none). The paid and cancelled paths above are unchanged, and the e2e covers the free one (`TestOrdersPricedWithAReferralCode`).*
- *Update (phase 13, 2026-12-22, C23): `paid` is no longer always final. When an admin cancels an event, orders consumes `catalog.event.cancelled` and only records it in `cancelled_events`; a worker built like the expiry sweeper then takes the event's paid orders in batches with `SKIP LOCKED` and moves each to `refunding` with its `orders.refund.requested`, in one transaction. An order whose payment lands after the cancel is found on a later pass, so the two consumers need no lock between them. An order of 0 goes straight to `refunded`, with no payments call. The order keeps why (`refund_cause`, `refund_message`), and `orders.order.refunded` carries it. If a payment found its hold released by the cancel before orders heard of it, the refund is first marked `hold_lapsed`, and the worker corrects the order's cause; a message already sent keeps the first one. A refund that keeps failing stays `refunding` and shows as in progress in the admin's counts. Covered end to end by `TestCancelRefundsItsOrders`.*
