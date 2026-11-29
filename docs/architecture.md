# ticketmesh — architecture

```
                         ┌──────────────────────── docker compose / GCP ─────────────────────────┐
 client ──HTTPS──▶ gateway (Go) ──HTTP──▶ [auth-sidecar → catalog (Node/TS)]      ── MongoDB API
                   │  routing, request-id,       [auth-sidecar → inventory (Go)]  ── Postgres
                   │  timeouts, rate limit,      [auth-sidecar → orders (Python)] ── Postgres
                   │  breaker, WS upgrade
                   │                             [auth-sidecar → notifier (Node/TS)] ── MongoDB API + WS
                   └──HTTP──▶ auth (Go) ── Postgres   (issues JWT RS256, serves JWKS + OIDC discovery)

   payments (Python) ── Postgres     no public API, no sidecar: it only talks to NATS

   orders ──gRPC──▶ inventory              all producers ──outbox──▶ NATS JetStream ──▶ idempotent consumers
```

## Services

| Service | Language | Store | Responsibility |
|---|---|---|---|
| `gateway` | Go (`net/http`, `httputil.ReverseProxy`) | Redis (rate limit, phase 8) | Single entry point: route table from config, request ID, timeouts, body limits, per-upstream circuit breaker, WebSocket pass-through, aggregated health |
| `auth` | Go | Postgres | Users and roles, login, access and refresh tokens (RS256), `/.well-known/openid-configuration`, `/.well-known/jwks.json`, key rotation |
| `auth-sidecar` | Go | none (JWKS cache) | Runs next to each service. Validates `iss`, `aud`, `exp`, signature and required scopes per route. Injects `X-User-Id` and `X-User-Roles`. Strips spoofed identity headers |
| `catalog` | Node 22 + TypeScript (Fastify) | MongoDB API | Venues, events, seat maps (document-shaped, variable layout). Emits `catalog.event.published` |
| `inventory` | Go | Postgres (seats, holds; Redis only if load tests justify it, ADR 0005) | Seat state machine `available → held → sold`, atomic holds, expiry sweeper, gRPC `Hold/Confirm/Release/Get` |
| `orders` | Python 3.12, FastAPI, SQLAlchemy 2, Alembic | Postgres | Orders with `Idempotency-Key`. Owns the order state machine of the payment saga (choreography, ADR 0007): confirm, release, refund request, expiry |
| `payments` | Python 3.12, FastAPI (health only) | Postgres | Charges on `orders.order.placed`, refunds on `orders.refund.requested`. Simulated provider chosen by the client's `paymentToken`. Idempotent per `order_id` and per payment |
| `notifier` | Node 22 + TypeScript | MongoDB API | Consumes saga events, stores the notification log, pushes to buyers over WebSocket |

## Why each store

- **Postgres:** money and seats. These need strong consistency, row locks, uniqueness constraints (`UNIQUE(event_id, seat_id)` on sales), and the outbox written in the same transaction as the state change.
- **Redis:** short-lived, very hot state: holds (`SET NX PX`), rate-limit buckets, the waiting-room sorted set. Losing it costs availability, not correctness, because Postgres is the source of truth for sales.
- **MongoDB API:** catalog and notifications. Read-heavy, document-shaped data whose schema changes per venue. Locally this is MongoDB 8. On GCP it is Firestore with MongoDB compatibility (see [ADR 0001](adr/0001-document-store-mongodb-api-on-firestore.md)).

## Communication

- **Synchronous:**
  - REST/JSON from client → gateway → services;
  - gRPC orders → inventory, for the hold confirmation inside the saga (typed contract, deadlines).
- **Asynchronous:** NATS JetStream.
  - One stream per producing context: `CATALOG`, `ORDERS`, `PAYMENTS`; plus `DLQ` (`dlq.>`, 14 days), owned by the consumers.
  - Durable pull consumers with explicit ack, `MaxDeliver` set, and a dead-letter subject.
- **Event envelope:** JSON, shaped after CloudEvents: `id`, `type`, `source`, `time`, `subject`, `data`, with `traceparent` carried in NATS headers. Each type has a JSON Schema in `contracts/events/`.
- **Outbox:** each producer writes the event in the same transaction as its state change. A relay publishes with `Nats-Msg-Id = event.id`, so JetStream also dedupes inside its window.
- **Inbox:** each consumer stores processed `event.id` values in the same transaction as its effect. Duplicates are acked and skipped.

## Auth model

The gateway does not decide authorization. It forwards the bearer token and rate-limits by IP, or by token subject once auth exists. Each sidecar validates the token against the auth service's JWKS (cached, refreshed on an unknown `kid`) and enforces the route's scopes. The service behind it binds to `127.0.0.1` and trusts only the sidecar's headers.

How the sidecar sits next to its service:
- **Compose:** `network_mode: service:<svc>-sidecar` shares the network namespace.
- **GCP:** Cloud Run multi-container (sidecar is the ingress container).

## Cross-cutting

- **Config:** env vars only, validated at startup (fail fast).
- **Health:**
  - `/healthz` is the process liveness check;
  - `/readyz` pings each dependency with a short timeout.
- **Shutdown:** on SIGTERM, flip readiness to failing, stop accepting work, drain in-flight requests and consumers within a deadline, then close pools.
- **Logs:** JSON to stdout with `ts`, `level`, `service`, `msg`, `request_id`, `trace_id`.
  - Go: `slog`;
  - Node: `pino`;
  - Python: `structlog`.
- **Telemetry:** OpenTelemetry SDK in every service → OTel Collector → Jaeger (traces) and Prometheus (metrics) → Grafana.

## Testing strategy

| Level | What | Where |
|---|---|---|
| Unit | Pure logic: routing, state machines, validation | Each service, no I/O |
| Contract | Event JSON Schemas (producer output and consumer input both validated against `contracts/`), `buf breaking` on the proto | Each service plus CI |
| Integration | Service against real Postgres / Mongo / Redis / NATS, found through `*_TEST_URL` env vars (CI service containers locally or in CI). Skipped when unset; the CI job fails if any is skipped | Each service |
| E2E | The whole stack in Compose, driven through the gateway only | `e2e/` (Go test module) |
| Load | k6 against the hold path. Results only in `verified-facts.md` | `load/` |

## Repository layout

```
gateway/  auth/  sidecar/  catalog/  inventory/  orders/  payments/  notifier/
contracts/ (events JSON Schema, proto)   e2e/   load/   infra/terraform/   docs/
docker-compose.yml   commitlint.config.mjs   .github/workflows/
```

## GCP target (Terraform, `infra/terraform/`)

- **Compute:** Cloud Run services (one per service, with its sidecar as a second container); gateway is the only public service.
- **Data:**
  - Cloud SQL for PostgreSQL (one instance, one database per service, private IP);
  - Memorystore for Redis;
  - Firestore Enterprise with MongoDB compatibility.
- **Platform:**
  - Artifact Registry;
  - Secret Manager (JWT signing key, DB passwords);
  - a Serverless VPC connector;
  - one service account per service with least-privilege IAM.
- **NATS:** pending ADR 0002.
- **Modules:** `network`, `data`, `service` (reused per service), `observability`. Environments are `envs/dev` and `envs/prod` with remote state in GCS (state locking is built in).
- **CI:** `fmt`, `validate`, `tflint`, `trivy config` and `plan`. There is no automatic apply.
