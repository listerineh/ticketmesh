# ADR 0009 — GCP: Cloud Run that scales to zero, Pub/Sub push instead of NATS

- Status: accepted (Terraform written and tested on mocks; not yet applied)
- Date: 2026-11-29
- Supersedes: the GCP proposal of [ADR 0002](0002-message-broker-nats-jetstream.md) (NATS stays the local and CI broker)

## Context

Phase 9 puts ticketmesh on GCP with one hard rule from the spec: the monthly bill must be as close to $0 as possible. That rules out anything billed while idle (Cloud SQL, Memorystore, GKE, a Serverless VPC Access connector, Cloud NAT).

What is left is mostly free tiers:

- Cloud Run, billed per request and scaling to zero;
- one free `e2-micro` VM per billing account;
- Pub/Sub's first 10 GiB a month;
- three free Cloud Scheduler jobs;
- one Firestore database with MongoDB compatibility.

ADR 0002 proposed NATS on the free `e2-micro`. That stopped fitting for two reasons:

1. **There is only one free VM, and Postgres needs it.** Postgres serves four services; NATS would have needed a second VM, which is billed.
2. **A service that scales to zero cannot hold a pull consumer.** JetStream consumers and the relay loops assume a process that is always up. On Cloud Run, an instance exists only while it serves a request.

## Decision

### Transport: NATS locally, Pub/Sub on GCP, same code

Each service picks its bus with `*_BUS=nats|pubsub`. The processors already returned `ack | retry | poison` without knowing the transport (ADR 0002), so Pub/Sub is one adapter per side.

- **Publish:** the outbox relay publishes to a topic named after the subject's first token (`catalog`, `orders`, `payments`). It uses Pub/Sub's REST API with a token from the metadata server, or the emulator via `PUBSUB_EMULATOR_HOST`. The subject travels as an attribute.
- **Consume:** Pub/Sub *pushes* to `POST /internal/pubsub/<subscription>`. The answer decides what happens next:
  - `204`: processed;
  - `503`: transient failure; Pub/Sub retries with 1–30 s backoff;
  - `422`: poison message; after 5 attempts the dead-letter policy parks it on a dead-letter topic, kept 7 days.

  Each subscription is filtered on `attributes.subject`, so a consumer receives only what its NATS consumer would.
- **Dedup:** Pub/Sub push has no `Nats-Msg-Id` window, so only the consumers' inbox (ADR 0002, layer 2) remains. It was always the layer that guaranteed exactly-once effects.

### Nothing runs between requests

- **Outbox drain:** a write that commits an outbox row drains the outbox before it answers. Draining after the response is not an option: Cloud Run may freeze the instance right after it answers.
- **Scheduler ticks:** periodic work (orders' expiry sweeper, and a safety re-drain of the catalog and payments outboxes) runs on `POST /internal/tick`, called by Cloud Scheduler.
- **Inventory has no tick.** Three jobs are free, and inventory's hold sweep is housekeeping: a lapsed hold is reclaimable at once (ADR 0005). A fourth job would cost $0.10/month.

### The sidecar still authorizes everything

Internal services use `INGRESS_TRAFFIC_INTERNAL_ONLY`. Only the VPC, and Pub/Sub and Scheduler from the same project, can reach them. Cloud Run's invoker IAM is off; the sidecar remains the single place where a credential becomes an identity (ADR 0004).

- **User traffic:** the sidecar checks user JWTs, as it does locally.
- **Google traffic:** a new `google` rule accepts Google-signed OIDC tokens, with the audience set to the service's own URL and the email of one *invoker* service account. Only `/internal/*` allows that rule.
- **One port:** Cloud Run gives a service one port, so the sidecar can serve HTTP and h2c gRPC on it. Inventory needs this, because orders calls it over gRPC (TLS to `run.app:443`).
- **URLs:** Cloud Run URLs are deterministic (`https://<service>-<project number>.<region>.run.app`). Terraform computes the issuer, gateway routes and audiences up front, with no dependency cycle.

### Data

- **Postgres:**
  - one container on the free `e2-micro`, with no public IP;
  - the image comes through an Artifact Registry Docker Hub proxy over Private Google Access, so no Cloud NAT;
  - nightly `pg_dumpall` to a create-only bucket.
- **Credentials, none in Terraform state:**
  - each service's DSN is a Secret Manager secret, written with `secret_data_wo` from an ephemeral password;
  - the VM reads the same secrets at boot to sync its roles;
  - the superuser password is generated on the VM and never leaves it.
- **Mongo:** catalog and notifier use Firestore Enterprise with MongoDB compatibility. They authenticate as their own service account (`MONGODB-OIDC`, `roles/datastore.user`), with no password (ADR 0001).

## Cost (list prices and free tiers, checked 2026-11-29)

| Piece | Free tier used | Expected |
|---|---|---|
| Cloud Run, 7 services | 180k vCPU-s, 360k GiB-s, 2M requests a month (shared). Each instance bills 1 vCPU: app 0.75 + sidecar 0.25 | $0 |
| `e2-micro` + 20 GB standard disk | 1 VM, 30 GB-month | $0 |
| Pub/Sub | 10 GiB a month | $0 |
| Cloud Scheduler, 3 jobs | 3 jobs | $0 |
| Firestore Enterprise | 1 GiB, 50k reads, 40k writes a day | ≈ $0; TTL deletes are billed, cents |
| Cloud Storage: state + backups | 5 GB-month | $0 |
| Artifact Registry | 0.5 GB (2 versions kept per image, 30-day proxy cache) | $0 |
| Secret Manager: 8 versions | 6 versions | ≈ $0.12/month |
| Direct VPC egress, internal IPs, firewall | — | $0 (same-region traffic) |

The total should be about **$0.12/month**. What can raise it: scale-out (`max_instances` is capped per service), egress to the internet, a second Mongo-compatible database, or a fourth Scheduler job. The Terraform validations refuse the last one and anything that would leave the free VM's shape or regions.

## Alternatives considered

- **NATS on a second VM.** Billed (only one `e2-micro` is free), and a pull consumer still needs an always-on process.
- **Cloud Run with `min_instances=1`, keeping the NATS loops.** It bills an idle instance around the clock, per service.
- **Eventarc.** It routes Pub/Sub into Cloud Run with the same push semantics, plus a layer with nothing to add here.
- **Cloud SQL.** The smallest instance is billed every hour it exists.
- **Cloud NAT for the VM.** About $1/month plus traffic, only to pull an image. The registry proxy over Private Google Access does the same for $0.

## Consequences

- **One codebase, two transports.** Every service has a NATS path and a Pub/Sub path, and the e2e suite covers only NATS. The Pub/Sub adapters are covered by unit tests with captured HTTP; a Pub/Sub emulator e2e is still to do.
- **Duplicated adapters.** `pubsub.py` is copied between orders and payments, like `consumer.py` before it, and the TypeScript adapters are copied between catalog and notifier. A shared package is debt, written down here.
- **The notifier runs as one instance.** Without NATS, the live fan-out is in-process: the instance that receives a push must hold the buyer's socket. Cloud Run also ends a WebSocket at the request timeout, at most 60 minutes, so clients reconnect (with a new ticket). The same holds for events' public channels (C3, 2026-12-08): the `inventory` topic pushes each availability change to that one instance, which holds every page's socket. Inventory publishes it synchronously, with a 2 s deadline, adding one Pub/Sub call to each hold on GCP.
- **The WebSocket ticket is in the URL.** `?ticket=` can appear in request logs. It is single-use and lives 30 s, and the service's own logger strips the query string. Google's request logs and an OTel `url.query` attribute would still record it.
- **Auth seeds its accounts from secrets.** `AUTH_DEV_SEED_CLIENTS` (the orders client) and `AUTH_DEV_SEED_ORGANIZER` (the demo organizer) were meant for local and e2e only. On GCP they are the only way to register those accounts, until auth has an admin path.
- **Postgres traffic is not TLS** (`sslmode=disable`). It never leaves the VPC: Cloud Run reaches the VM over Direct VPC egress, and the firewall admits 5432 from the Cloud Run subnet only.
- **Telemetry is off on GCP** (`OTEL_SDK_DISABLED=true`). ADR 0003 is still to be decided for GCP.
- **Unverified until applied:**
  - **Rate limit:** whether `GATEWAY_TRUSTED_PROXIES` can be set so the per-IP limit sees the client behind Cloud Run's front end.
  - **Mongo databases:** whether Firestore accepts two logical Mongo databases in one Firestore database (both services use `ticketmesh` for now).
  - **Mongo driver:** that the driver's `MONGODB-OIDC` (`ENVIRONMENT:gcp`) works from Cloud Run.
  - **Mongo features:** that Firestore's MongoDB compatibility accepts every operation and index catalog and notifier use, such as TTL indexes and `findOneAndDelete`.
