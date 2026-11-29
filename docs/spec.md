# ticketmesh — spec

## Objective

A distributed ticketing backend for flash sales: many buyers compete for the same seats in a short window, and the system must never sell a seat twice. It is a portfolio and learning project. Every piece (gateway, auth, events, sagas, observability, infrastructure) is built from scratch and explained as it is built.

## Users

- **Buyer:** browses events, holds seats, pays and receives a ticket.
- **Organizer:** creates venues and events and publishes them for sale.
- **Operator (the developer):** runs the system locally, reads traces and metrics, and deploys the infrastructure with Terraform.

## Core flows

1. An organizer creates an event with a seat map and publishes it. The catalog emits `catalog.event.published`.
2. Inventory materialises one row per seat for that event (an async, idempotent consumer).
3. A buyer browses the catalog, a read-heavy path through the gateway.
4. A buyer holds N seats. Inventory takes the hold atomically with a TTL, in Postgres (ADR 0005: the load test kept Redis out).
5. The buyer places an order (`Idempotency-Key`). The orders saga then runs:
   1. Confirm the hold (gRPC to inventory).
   2. Authorize payment (async).
   3. Either confirm the seats, or release them and compensate.
6. Payment succeeds → seats are sold, a ticket is issued, and the buyer is notified in real time over WebSocket.
7. The hold expires or payment fails → the seats go back to the pool and the order is cancelled.

## Non-functional requirements

- **Cost:** as cheap as possible, free by default.
  - Local runs use only open-source software.
  - Cloud choices prefer scale-to-zero and free tiers.
  - Every paid component needs an ADR with its monthly cost and a cheaper alternative considered (see ADR 0001 and ADR 0003).
- **No overselling:** proven with a concurrency test (N buyers on one seat → exactly 1 sale).
- **At-least-once delivery, exactly-once effects:**
  - a transactional outbox in every producer;
  - an inbox / dedupe table in every consumer.
- **Zero-trust service-to-service:** every service sits behind an auth sidecar that validates JWTs against JWKS. Services listen on loopback only.
- **Observability:** OpenTelemetry traces across HTTP, gRPC and NATS (W3C `traceparent` in message headers), RED metrics per service, and JSON logs that carry `trace_id`.
- **Operability:** 12-factor config from env, `/healthz` (liveness) and `/readyz` (dependencies), graceful shutdown that drains in-flight requests and consumers.
- **Reproducibility:**
  - `docker compose up` runs the whole system locally;
  - Terraform describes the GCP target;
  - CI runs everything with real dependencies.

## Out of scope

Real payment providers (the payments service simulates one, with injectable failures), a frontend, multi-region deployment, and refunds after a ticket is issued.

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
- `terraform plan` for GCP is clean, with tflint and trivy passing.

## Open questions

- NATS on GCP: GKE Autopilot or a Compute Engine instance with a persistent disk (see ADR 0002, pending).
- Waiting room for flash sales: in the gateway, or as its own service (decide in phase 8).
