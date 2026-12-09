# ticketmesh — architecture

## The system at a glance (local, Docker Compose)

Every service except the gateway, auth and (locally) payments sits behind its own **auth sidecar**:
- the service listens on `127.0.0.1` only, inside the sidecar's network namespace;
- the sidecar is the only thing that can reach it, and the only thing that turns a credential into an identity (ADR 0004).

```mermaid
flowchart LR
    client([client]) -->|HTTPS| gw[gateway<br/><sub>routing · rate limit · breakers · deadlines</sub>]
    gw --> auth[auth<br/><sub>JWT RS256 · JWKS · OIDC discovery</sub>]

    subgraph pc[catalog]
        sc1[sidecar :4000] --> cat[catalog<br/><sub>127.0.0.1:3000</sub>]
    end
    subgraph pi[inventory]
        sc2[sidecar :4000 HTTP<br/>:4001 gRPC] --> inv[inventory<br/><sub>127.0.0.1:8082 · gRPC :9090</sub>]
    end
    subgraph po[orders]
        sc3[sidecar :4000] --> ord[orders<br/><sub>127.0.0.1:8083</sub>]
    end
    subgraph pn[notifier]
        sc4[sidecar :4000<br/><sub>HTTP + WebSocket</sub>] --> notif[notifier<br/><sub>127.0.0.1:3001</sub>]
    end
    pay[payments<br/><sub>no HTTP API locally</sub>]

    gw --> sc1 & sc2 & sc3 & sc4
    ord -->|gRPC + service token| sc2
    ord -.->|client_credentials| auth
    sc1 & sc2 & sc3 & sc4 -.->|JWKS, cached| auth

    auth --> pga[(Postgres auth)]
    inv --> pgi[(Postgres inventory)]
    ord --> pgo[(Postgres orders)]
    pay --> pgp[(Postgres payments)]
    cat & notif --> mongo[(MongoDB API)]

    cat & ord & pay -.->|outbox relay| nats{{NATS JetStream<br/><sub>CATALOG · ORDERS · PAYMENTS · DLQ</sub>}}
    nats -.->|durable consumers + inbox| inv & ord & pay & notif
```

Solid arrows are synchronous calls; dotted arrows are asynchronous or background (events, token fetches, JWKS refresh).

## Services

| Service | Language | Store | Responsibility |
|---|---|---|---|
| `gateway` | Go (`net/http`, `httputil.ReverseProxy`) | none (rate-limit buckets and breakers in memory, ADR 0008) | Single entry point. It does no authorization. Route table from config, request ID, body limits, per-IP rate limit (strict writes, lenient reads), per-upstream circuit breaker, request deadline (`X-Request-Deadline`), WebSocket pass-through, aggregated readiness |
| `auth` | Go | Postgres | Users and roles, login, RS256 access tokens, `client_credentials` service tokens (ADR 0006), `/.well-known/openid-configuration`, `/.well-known/jwks.json`, key rotation by adding a `.pem` |
| `sidecar` | Go (same module as auth, `identity/`) | none (JWKS cache) | Runs next to each service. Default-deny route policy, token checks, trusted identity headers, deadline check, HTTP and gRPC (see [The sidecar](#the-sidecar)) |
| `catalog` | Node 22 + TypeScript (Fastify) | MongoDB API | Venues, events, seat maps (document-shaped, variable layout). Publish writes `catalog.event.published` to an outbox |
| `inventory` | Go | Postgres (seats and holds; no Redis, ADR 0005) | Materialises seats from `catalog.event.published`. Seat state machine `available → held → sold`: atomic, idempotent holds with a TTL, swept. Buyer HTTP API, plus gRPC `Hold/Confirm/Release/Get` for services |
| `orders` | Python 3.12, FastAPI, SQLAlchemy 2, Alembic | Postgres | Orders with `Idempotency-Key`, holding seats over gRPC with a service token. Owns the order state machine of the payment saga (choreography, ADR 0007): confirm, release, refund request, expiry |
| `payments` | Python 3.12, FastAPI (health only locally) | Postgres | Charges on `orders.order.placed`, refunds on `orders.refund.requested`. Simulated provider chosen by the client's `paymentToken`. Idempotent per `order_id` and per payment |
| `notifier` | Node 22 + TypeScript (Fastify) | MongoDB API | Consumes `orders.order.{paid,cancelled,expired,refunded}` and stores each notification once (its `_id` is the event id). Fans out on core NATS to every replica and pushes over WebSocket after a single-use ticket handshake (ADR 0008). Also sends inventory's availability changes to each event's public channel (C3) |

## The sidecar

The sidecar is the system's only authorization point. The gateway forwards the bearer token untouched. Each service trusts the `X-User-*` headers because nothing but its sidecar can reach it.

```mermaid
flowchart TD
    in([request]) --> strip[drop any incoming X-User-Id / X-User-Roles / X-User-Scopes]
    strip --> dl{X-Request-Deadline<br/>already passed?}
    dl -->|yes| r504[504 deadline_exceeded]
    dl -->|no| pol{route in SIDECAR_POLICY?<br/><sub>METHOD /prefix=rule, longest prefix</sub>}
    pol -->|no| deny[default deny]
    pol -->|public| fwd
    pol -->|authenticated · role:X| jwt{user JWT valid?<br/><sub>RS256 from JWKS · iss · aud · exp<br/>alg=none and HS256 refused</sub>}
    pol -->|google| oidc{Google OIDC token?<br/><sub>Google signature · audience = this service<br/>email in SIDECAR_GOOGLE_INVOKERS</sub>}
    jwt -->|no| r401[401]
    jwt -->|yes, but role missing| r403[403]
    jwt -->|yes| setu[X-User-Id = sub<br/>X-User-Roles = roles]
    oidc -->|no| r401
    oidc -->|yes| setg[X-User-Id = google:email<br/>X-User-Roles = google]
    setu & setg --> fwd[forward to 127.0.0.1]
```

The rules and what uses them:

| Rule | Who passes | Used for |
|---|---|---|
| `public` | anyone | event and seat reads; the WebSocket upgrade, whose credential is the single-use ticket; an event's live channel |
| `authenticated` | any valid user token | reading one's own orders and holds |
| `role:buyer`, `role:organizer` | a user token with that role | holds, orders, WebSocket tickets / creating events |
| `role:service` | a `client_credentials` token | inventory's gRPC service (orders) |
| `google` | a Google-signed OIDC token for this service, from the invoker account | `/internal/pubsub/*` and `/internal/tick` on GCP (ADR 0009) |

How the sidecar sits next to its service:
- **Compose:** the sidecar joins the service's network namespace (`network_mode: service:<svc>`), so the service's loopback port is reachable only from it.
- **Cloud Run:** a multi-container service. The sidecar is the ingress container on the one port Cloud Run exposes, and the app listens on loopback. When a service speaks gRPC (inventory), the sidecar serves HTTP/1.1 and h2c on that single port and routes by protocol.

## Why each store

- **Postgres:** money and seats. These need strong consistency, row locks, uniqueness constraints (`UNIQUE(event_id, seat_id)` on sales), and the outbox written in the same transaction as the state change.
- **Redis: not used.** It was planned for holds, rate-limit buckets and a waiting room.
  - **Holds:** stayed in Postgres after the phase 8 load test (ADR 0005).
  - **Rate limiting:** in memory per gateway replica (ADR 0008).
  - **Waiting room:** dropped from scope.

  Add it only when a measurement asks for it.
- **MongoDB API:** catalog and notifications. Read-heavy, document-shaped data whose schema changes per venue. Locally this is MongoDB 8. On GCP it is Firestore Enterprise with MongoDB compatibility (ADR 0001, ADR 0009).

## Communication

- **Synchronous:**
  - REST/JSON from client → gateway → sidecar → service;
  - gRPC orders → inventory to take, confirm and release holds (typed contract, deadlines, a service token checked by inventory's sidecar).
- **Asynchronous:** locally NATS JetStream, on GCP Pub/Sub push ([ADR 0002](adr/0002-message-broker-nats-jetstream.md), [ADR 0009](adr/0009-gcp-cloud-run-and-pubsub.md)).
  - **NATS:**
    - one stream per producing context: `CATALOG`, `ORDERS`, `PAYMENTS`; plus `DLQ` (`dlq.>`, 14 days), owned by the consumers;
    - durable pull consumers with explicit ack, `MaxDeliver=5` and 1/5/15/30 s backoff, then a dead-letter subject.
  - **Pub/Sub:**
    - one topic per stream;
    - one push subscription per consumer, filtered on the `subject` attribute;
    - the consumer answers 204 / 503 / 422, and after 5 attempts the message goes to a dead-letter topic.
- **Event envelope:** JSON, shaped after CloudEvents: `id`, `type`, `source`, `time`, `subject`, `data`. `traceparent` travels in NATS headers or Pub/Sub attributes. Each type has a JSON Schema in `contracts/events/`.
- **Outbox:** each producer writes the event in the same transaction as its state change.
  - **NATS:** a relay loop publishes with `Nats-Msg-Id = event.id`, so JetStream also dedupes inside its window.
  - **Pub/Sub:** the outbox is drained before the response; a scheduler tick re-drains anything left.
- **Live availability, the exception (C3):** `inventory.availability.changed` is not an outbox event. Each transaction that changes an event's seats or zones bumps `event_inventory.availability_seq` as its last statement (the row lock lasts only until commit, so numbers follow commit order) and, after commit, publishes what it changed: on **core NATS** locally, fire and forget; on GCP to the `inventory` Pub/Sub topic, synchronously with a 2 s deadline (Cloud Run may freeze an instance once it has answered). A lost or late message is a gap the page fills by reading C2 again, which answers the `seq` its state includes. The notifier sends each change to the event's public channel, `GET /v1/notifications/events/{eventId}/ws`: anonymous and read-only, at most 4 sockets per client address and event (the gateway's `X-Client-Ip`) and 10,000 per instance, 429 before the upgrade.
- **Inbox:** each consumer stores processed `event.id` values in the same transaction as its effect. Duplicates are acked and skipped. This is the dedup that holds on both transports.

### The payment saga (choreography, ADR 0007)

```mermaid
stateDiagram-v2
    direction LR
    [*] --> awaiting_payment: POST /v1/orders<br/>hold over gRPC, outbox orders.order.placed
    awaiting_payment --> paid: payments.payment.succeeded<br/>ConfirmHold
    awaiting_payment --> cancelled: payments.payment.failed<br/>ReleaseHold (kept if from the buyer's hold)
    awaiting_payment --> expired: hold lapsed (sweeper)
    awaiting_payment --> refunding: succeeded, but the hold was lost
    refunding --> refunded: payments.payment.refunded
    paid --> [*]
    cancelled --> [*]
    expired --> [*]
    refunded --> [*]
```

Each final state emits `orders.order.<state>`, which the notifier pushes to the buyer.

## Local and GCP

The code is the same; configuration picks the platform. On GCP, nothing runs between requests: services scale to zero (ADR 0009).

| Concern | Local (Compose) | GCP (`infra/terraform`) |
|---|---|---|
| Compute | one container per service + sidecar | Cloud Run, internal ingress except the gateway, `min_instances = 0`, 1 vCPU per instance (app 0.75 + sidecar 0.25) |
| Events | NATS JetStream, pull consumers, relay loops | Pub/Sub push to `/internal/pubsub/*`, outbox drained inline, Cloud Scheduler ticks to `/internal/tick` (orders, catalog, payments) |
| Who may call `/internal` | not exposed | the invoker service account's OIDC token, checked by the sidecar (`google` rule) |
| Postgres | one container per service | one container on the free `e2-micro`, a database and role per service, no public IP, nightly `pg_dumpall` to Cloud Storage |
| MongoDB API | MongoDB 8 | Firestore Enterprise, one database, `MONGODB-OIDC` with the service's own identity |
| Service URLs | Compose DNS names | deterministic `https://<service>-<project number>.<region>.run.app`, computed by Terraform |
| orders → inventory gRPC | plaintext h2c to the sidecar's `:4001` | TLS to `inventory…run.app:443`, h2c end to end |
| Notifier fan-out | core NATS to every replica | in-process; the notifier runs as one instance |
| Secrets | dev values in Compose | Secret Manager, written with `secret_data_wo` (never in state) |
| Network | one Compose network | VPC with Direct VPC egress for Cloud Run (no connector), Private Google Access, no Cloud NAT; 5432 open only from the Cloud Run subnet |
| Telemetry | OTel → Collector → Jaeger, Prometheus, Grafana | off (`OTEL_SDK_DISABLED`) until ADR 0003 is decided for GCP |

## Cross-cutting

- **Config:** env vars only, validated at startup (fail fast). The bus is chosen per service with `*_BUS=nats|pubsub`.
- **Health:**
  - `/healthz` is the process liveness check;
  - `/readyz` pings each dependency with a short timeout.
- **Shutdown:** on SIGTERM, flip readiness to failing, wait a drain delay, stop accepting work, drain in-flight requests and consumers within a deadline, then close pools. The notifier closes its WebSockets with 1001.
- **Logs:** JSON to stdout with `ts`, `level`, `service`, `msg`, `request_id`, `trace_id`. Query strings are never logged, because on `/ws` the query carries the ticket.
  - Go: `slog`;
  - Node: `pino`;
  - Python: `structlog`.
- **Telemetry:** OpenTelemetry SDK in every service → OTel Collector → Jaeger (traces) and Prometheus (metrics) → Grafana.

## Testing strategy

| Level | What | Where |
|---|---|---|
| Unit | Pure logic: routing, state machines, validation, the sidecar's policy and token checks, the Pub/Sub adapters (captured HTTP) | Each service, no I/O |
| Contract | Event JSON Schemas (producer output and consumer input both validated against `contracts/`), `buf breaking` on the proto | Each service plus CI |
| Integration | Service against real Postgres / Mongo / NATS, found through `*_TEST_URL` env vars (CI service containers locally or in CI). Skipped when unset; the CI job fails if any is skipped | Each service |
| E2E | The whole stack in Compose, driven through the gateway only (NATS mode) | `e2e/` (Go test module) |
| Load | k6 against the hold path. Results only in `verified-facts.md` | `load/` |
| Infrastructure | `terraform fmt`, `validate`, tflint, trivy, and `terraform test` on mock providers (no GCP access) | `infra/terraform/`, `make tf-check`, CI |

## Repository layout

```
gateway/   identity/ (auth + sidecar)   catalog/   inventory/   orders/   payments/   notifier/
contracts/ (event JSON Schemas, proto)   e2e/   load/   observability/   infra/terraform/   docs/
docker-compose.yml   Makefile   commitlint.config.mjs   .github/workflows/
```

## GCP target (Terraform, `infra/terraform/`)

The full reasoning and the cost table are in [ADR 0009](adr/0009-gcp-cloud-run-and-pubsub.md). Expected cost: about $0.12/month.

- **Layout:**
  - `bootstrap/` creates the versioned GCS bucket for remote state (the `gcs` backend locks natively);
  - `prod/` is the one environment;
  - modules: `network`, `data` (the Postgres VM, its DSN secrets and backups), `service` (one Cloud Run service with its sidecar, reused seven times), `messaging` (topics, push subscriptions, dead-letter, Scheduler).
- **Compute:** seven Cloud Run services; the gateway is the only public one. Each service has its own service account and reads only its own secrets.
- **Data:**
  - Postgres in a container on the free `e2-micro` (no Cloud SQL: billed while idle);
  - Firestore Enterprise with MongoDB compatibility, one database for catalog and notifier;
  - no Memorystore (see Redis above).
- **Platform:**
  - Artifact Registry for the images, plus a Docker Hub proxy so the VM pulls without NAT;
  - Secret Manager for DSNs, auth's signing key and seeds; passwords are generated as ephemeral values and never reach state.
- **CI:** `fmt`, `validate`, `tflint`, `trivy config` and `terraform test`. `plan` and the image build need credentials (Workload Identity Federation, phase 10). There is no automatic apply.
