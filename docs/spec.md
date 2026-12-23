# ticketmesh — spec

## Objective

A distributed ticketing backend for flash sales: many buyers compete for the same seats in a short window, and the system must never sell a seat twice. It is a portfolio and learning project. Every piece (gateway, auth, events, sagas, observability, infrastructure) is built from scratch and explained as it is built.

## Users

- **Buyer:** browses events, holds seats, pays and receives a ticket.
- **Organizer:** creates venues and events and publishes them for sale.
- **Operator (the developer):** runs the system locally, reads traces and metrics, and deploys the infrastructure with Terraform.

## Core flows

1. A business member creates an event with a seat map and publishes it (an organizer, in the first phases; businesses since phase 11). The catalog emits `catalog.event.published`.
2. Inventory materialises one row per seat for that event (an async, idempotent consumer).
3. A buyer browses the catalog, a read-heavy path through the gateway.
4. A buyer holds N seats. Inventory takes the hold atomically with a TTL, in Postgres (ADR 0005: the load test kept Redis out).
5. The buyer places an order (`Idempotency-Key`). Orders takes the hold over gRPC and emits `orders.order.placed`; the saga then runs on events (ADR 0007):
   1. Payments charges the buyer (async) and emits the result.
   2. On success, orders confirms the hold over gRPC; on failure, it releases the seats, except for an order placed from the buyer's own hold (`holdId`, C5): that hold stays theirs, so another card may pay for it before it lapses.
   3. If the money arrived but the hold was lost, orders asks payments for a refund.
6. Payment succeeds → seats are sold, a ticket is issued, and the buyer is notified in real time over WebSocket.
7. The hold expires or payment fails → the seats go back to the pool and the order is cancelled.
8. Every page open on an event sees each hold, release and sale as it happens (C3). Inventory numbers each change to the event's seats and zones, and the notifier sends it on the event's public channel. A page that misses a change reads the availability again.

## Non-functional requirements

- **Cost:** as cheap as possible, free by default.
  - Local runs use only open-source software.
  - Cloud choices prefer scale-to-zero and free tiers.
  - Every paid component needs an ADR with its monthly cost and a cheaper alternative considered (see ADR 0001 and ADR 0003).
- **No overselling:** proven with a concurrency test (N buyers on one seat → exactly 1 sale).
- **At-least-once delivery, exactly-once effects:**
  - a transactional outbox in every producer;
  - an inbox / dedupe table in every consumer.
- **Zero-trust service-to-service:** every service sits behind an auth sidecar that validates JWTs against JWKS (and, on GCP, Google OIDC tokens for Pub/Sub push and Scheduler). Services listen on loopback only.
- **Observability:** OpenTelemetry traces across HTTP, gRPC and NATS (W3C `traceparent` in message headers), RED metrics per service, and JSON logs that carry `trace_id`.
- **Operability:** 12-factor config from env, `/healthz` (liveness) and `/readyz` (dependencies), graceful shutdown that drains in-flight requests and consumers.
- **Reproducibility:**
  - `docker compose up` runs the whole system locally;
  - Terraform describes the GCP target and is tested on mock providers;
  - CI runs everything with real dependencies.

## Out of scope

Taking real money (phase 17 adds Stripe in test mode only; until then the payments service simulates a provider, with injectable failures), a frontend, multi-region deployment, refunds a buyer asks for (an admin cancelling an event, with every paid order refunded, is phase 13), and a waiting room for flash sales (dropped in phase 8: the rate limit and breakers cover the overload cases measured).

## Conventions

- **Commits:** [Conventional Commits](https://www.conventionalcommits.org/) with the service as scope: `feat(gateway): …`, `fix(inventory): …`, `ci: …`, `infra(terraform): …`, `docs(adr): …`. Enforced by commitlint (a `commit-msg` hook locally, plus a CI check on every PR). Atomic commits: one logical change each, with tests.
- **Docs:**
  - a README in English and Spanish;
  - `docs/verified-facts.md` holds only measured numbers, each with its command and conditions;
  - ADRs live in `docs/adr/`.
- **Containers:** multi-stage builds, pinned base images, non-root runtime.
- **Terraform:** `fmt`, `validate`, `tflint` and `trivy` in CI. Never `apply` without a reviewed `plan -out=tfplan`.

## Success criteria

- Every phase in [plan.md](plan.md) ends with a green CI and an e2e test through the gateway.
- `verified-facts.md` records the oversell test, the saga under injected failures, and the latency and throughput of the hold path.
- The GCP Terraform passes `fmt`, `validate`, tflint, trivy and `terraform test` in CI (done in phase 9). A clean `terraform plan` against a real project needs credentials in CI and is phase 10.

## Open questions

- Telemetry on GCP: which free backend receives traces and metrics (ADR 0003, phase 10). It is off there for now.
- Resolved: NATS on GCP became Pub/Sub push (ADR 0009); the waiting room was dropped (phase 8).
