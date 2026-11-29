# ticketmesh — phased plan

Each phase is a thin vertical slice: it runs end to end in `docker compose`, has tests at every level that applies, and ends with a green CI. We stop at each phase boundary to review before starting the next.

| # | Slice | Builds | Tests that prove it | Done when |
|---|---|---|---|---|
| 0 | Foundations | Repo layout, Conventional Commits (commitlint hook + CI job), CI skeleton, spec/architecture/plan, ADR 0001 | commitlint rejects a bad message | docs reviewed, CI green |
| 1 | **Gateway + catalog** | **Gateway (Go):**<br>• route table from env<br>• reverse proxy<br>• request ID<br>• timeouts, body limit<br>• JSON logs, `/healthz` `/readyz`<br>• graceful shutdown<br><br>**Catalog (Node/TS, Fastify, Mongo):** create/list/get events with seat-map layout; Compose; multi-stage non-root images | **Unit:**<br>• gateway routing<br>• catalog validation<br><br>**Integration:** catalog ↔ real Mongo (`MONGO_TEST_URL`)<br><br>**E2E:** create and read an event through the gateway in Compose | `make e2e` green locally and in CI |
| 2 | Observability baseline | OTel SDK in gateway + catalog; Collector, Jaeger, Prometheus, Grafana in Compose; `trace_id` in logs; RED metrics | E2E asserts one trace spans gateway → catalog (Jaeger API) | trace visible, metrics scraped |
| 3 | Auth + sidecar | Auth service (Go, Postgres): users, login, RS256 JWT, JWKS, OIDC discovery, key rotation. Sidecar in front of catalog; `POST /events` needs `organizer` | **Unit:** token validation table (expired, wrong aud/iss, unknown kid, alg=none)<br><br>**Integration:** auth ↔ Postgres<br><br>**E2E:** 401 / 403 / 201 | catalog reachable only via sidecar |
| 4 | First async flow | NATS JetStream in Compose; catalog outbox (Mongo) + relay; inventory (Go, Postgres) consumes `catalog.event.published` with an inbox and materialises seats; `contracts/events` JSON Schemas | **Contract:** producer and consumer validate against the schemas<br><br>**Integration:** a duplicate delivery produces a single effect<br><br>**E2E:** publish → seats exist | redelivery is harmless |
| 5 | Seat holds | Inventory holds in **Postgres only** ([ADR 0005](adr/0005-seat-holds-in-postgres.md)):<br>• one conditional `UPDATE` with ordered row locks<br>• `Idempotency-Key`<br>• all-or-nothing, max 10 seats<br>• lapsed holds reclaimable at once<br>• sweeper with `SKIP LOCKED`<br><br>Buyer HTTP API behind the sidecar. `Confirm` is in the domain only. | **Concurrency:**<br>• 200 buyers on one seat → exactly 1 hold<br>• 50 buyers on overlapping sets → no seat in two holds, no deadlock<br>• e2e: 20 buyers through the gateway → 1×201, 19×409<br><br>**Expiry:** injected clock | the oversell proof is recorded in verified-facts |
| 6 | Orders + gRPC | Orders (FastAPI, SQLAlchemy 2, Alembic, Postgres): `POST /orders` with `Idempotency-Key` and an outbox → `orders.order.placed`.<br><br>gRPC `Hold/Confirm/Release` on inventory:<br>• `contracts/proto` with `buf lint` + `buf breaking`<br>• h2c through the sidecar<br>• service tokens (client credentials in auth) | **Unit:** state machine<br><br>**Contract:** proto, from both sides<br><br>**Integration:** idempotent replay against Postgres<br><br>**E2E:** hold → order | 50 concurrent identical keys → 1 order |
| 7 | Payments + saga | **Payments** (FastAPI, Postgres): simulated provider chosen by a client `paymentToken` (`tok_ok`, `tok_declined`, `tok_flaky`), idempotent by order id.<br><br>**Saga in orders** ([ADR 0007](adr/0007-payment-saga-by-events.md)): choreography over NATS; one transaction per event holding the order row lock across `ConfirmHold`/`ReleaseHold`; compensation by `orders.refund.requested`; expiry sweeper with `SKIP LOCKED`.<br><br>Every consumer: inbox, outbox, MaxDeliver 5 with backoff, DLQ. | **Integration (real Postgres):**<br>• 50 concurrent deliveries → 1 payment<br>• 20 concurrent succeeded events → 1 confirm<br>• inventory down → nothing written, redelivery completes<br>• sweeper skips an order being paid<br>• lapsed hold or late payment → refund<br><br>**E2E:**<br>• `tok_ok` → paid, seats sold<br>• declined / no token → cancelled, seats free<br>• `tok_flaky` → paid after redeliveries<br>• one trace crosses orders → payments → orders | saga invariants hold under injected failures |
| 8 | Notifier + resilience | Notifier (Node/TS, Mongo) with WebSocket through the gateway; gateway rate limit (Redis), per-upstream circuit breaker, deadline propagation; waiting room for flash sales; k6 load test, whose hold-path numbers decide whether a Redis front-gate for holds is worth its cost (ADR 0005) | **E2E:** WS receives `ticket.issued`<br><br>**Load:** k6 on the hold path | latency/throughput in verified-facts |
| 9 | Terraform on GCP | `infra/terraform`:<br>• modules `network`, `data`, `service`, `observability`<br>• Cloud Run with sidecars, Cloud SQL, Memorystore, Firestore Enterprise (Mongo compat), Artifact Registry, Secret Manager, per-service SAs<br>• GCS remote state<br>• NATS per ADR 0002 | **CI:** `terraform fmt -check`, `validate`, `tflint`, `trivy config`, `terraform test` for modules | clean `plan -out=tfplan`; no apply without review |

## Phase 1 in detail (the next one to build)

1. `gateway/`, Go 1.27, stdlib only, packages:
   - `config`: env parsing and validation, e.g. `ROUTES=/v1/events=http://catalog:3000`;
   - `proxy`: longest-prefix match, `httputil.ReverseProxy` with a per-upstream transport and timeouts, `X-Request-Id` generate-or-propagate, `X-Forwarded-*`;
   - `server`: `/healthz`, `/readyz` (pings every upstream's `/readyz`), SIGTERM drain.
2. `catalog/`, Node 22, TypeScript strict, Fastify 5, official `mongodb` driver, `zod` validation, `pino` logs:
   - `POST /v1/events` creates `draft` events;
   - `GET /v1/events?status=` lists them, with cursor pagination;
   - `GET /v1/events/:id` fetches one;
   - a unique index on `slug`.
3. `docker-compose.yml`: gateway, catalog and mongo with healthchecks. Only the gateway publishes a port.
4. Tests:
   - gateway unit tests (`httptest` upstreams);
   - catalog unit tests (vitest) and integration tests against a real Mongo given by `MONGO_TEST_URL`;
   - `e2e/` Go tests against `GATEWAY_URL`.
5. CI: per-service jobs, plus an e2e job that runs `docker compose up --wait` and then the e2e tests.
