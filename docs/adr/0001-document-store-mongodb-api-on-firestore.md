# ADR 0001 — Document store: code against the MongoDB API, run Firestore (MongoDB compatibility) on GCP

- Status: proposed
- Date: 2026-11-28

## Context

`catalog` and `notifier` need a document store. The access pattern is read-heavy, with rare writes, spiky reads during a flash sale, and documents of a few KiB.

Per-seat state does not live here: it lives in inventory (Postgres; Redis was dropped by ADR 0005), so an event document only holds the seat-map layout, not 50k seat states. The candidates on GCP are:

1. MongoDB Atlas (third-party, its own Terraform provider);
2. Firestore Standard, using the native Firestore API;
3. Firestore Enterprise with MongoDB compatibility.

## Prices used (list prices, us region, checked 2026-11-28 — re-check before relying on them)

| Option | Pricing model | Source |
|---|---|---|
| Atlas Flex | $8–30 / month. The base includes 5 GB and 100 ops/s. Pricing tiers stop at 500 ops/s, where a hard limit applies | mongodb.com/docs/atlas/billing/atlas-flex-costs |
| Atlas M10 | ≈ $0.08/h ≈ $57/month (2 vCPU, 2 GB RAM); varies by cloud/region | mongodb.com/pricing |
| Firestore Standard | $0.03 / 100k document reads, $0.09 / 100k writes, ≈ $0.15/GiB-month; free tier 50k reads + 20k writes per day | cloud.google.com/firestore/pricing |
| Firestore Enterprise (Mongo compat) | $0.05 / 1M read units (4 KiB), $0.26 / 1M write units (1 KiB), ≈ $0.23/GiB-month | cloud.google.com/firestore/enterprise/pricing |

## Estimate for this workload (arithmetic, not a measurement)

Assumptions: 10M catalog reads/month, 100k writes/month, documents of about 8 KiB, 5 GiB stored. No free tier counted.

| Option | Reads | Writes | Storage | ≈ Total / month |
|---|---|---|---|---|
| Atlas Flex | included up to the ops/s limit | included | included | $8–30, **but a sale spike above 500 ops/s hits the hard limit** |
| Atlas M10 | included | included | included | ≈ $57, fixed even when idle |
| Firestore Standard | 10M × $0.03/100k = $3.00 | 100k × $0.09/100k = $0.09 | ≈ $0.75 | ≈ $3.8 |
| Firestore Enterprise | 20M RU (2 per 8 KiB doc) × $0.05/1M = $1.00 | 800k WU × $0.26/1M = $0.21 | ≈ $1.15 | ≈ $2.4 |

A 1M-read spike in one hour costs about $0.10 on Enterprise and $0.30 on Standard. On Flex the same spike exceeds 500 ops/s and is throttled.

## Decision

- Application code uses the **MongoDB driver and API**.
- **Locally and in CI** this is real MongoDB 8 (Compose and Testcontainers).
- **On GCP** it is **Firestore Enterprise with MongoDB compatibility**, created by Terraform with `google_firestore_database` and `database_edition = "ENTERPRISE"`. This keeps one provider, IAM and billing.

Why:
- pay per use, at the lowest cost for this read-heavy and spiky pattern;
- serverless, with no ops/s ceiling like Flex;
- no idle cost like M10;
- the code stays portable to Atlas if needed.

Firestore Standard (native API) is rejected. It is cheap too, but it would mean a different SDK and query model, the emulator in place of Mongo locally, and losing the aggregation pipeline.

## Consequences and guardrails

- **Driver settings:** connect with `retryWrites=false`, because retryable writes are not supported on Firestore's MongoDB compatibility.
- **No change streams:** they are not in the 7.0 support table, and the release notes call them Preview. The catalog therefore uses the **outbox pattern**: an `outbox` collection is written in the same transaction as the event (transactions are supported, with optimistic concurrency) and a polling relay publishes it.
- **No GridFS, no hashed indexes.** Stick to the operators in the compatibility table. Phase 9 adds a CI smoke job against a real Firestore database before a prod plan.
- **Unverified:** whether the Terraform resource needs an explicit MongoDB-data-access argument (gcloud shows `--enable-mongodb-compatible-data-access`). Check the provider docs when writing the module.
- **Revisit** if sustained load makes per-unit pricing exceed a dedicated Atlas tier, or if a needed operator is missing.
