# ADR 0002 — Message broker: NATS JetStream, and where it runs on GCP

- Status: accepted for local and CI; superseded for GCP by [ADR 0009](0009-gcp-cloud-run-and-pubsub.md) (Pub/Sub push)
- Date: 2026-11-29

## Context

Services exchange integration events asynchronously: `catalog.event.published` today, the order saga later. The broker needs:
- **durable at-least-once delivery** with explicit acks and redelivery with backoff;
- **publisher-side deduplication**, so a relay retry does not create a second message;
- **cheap local runs**: one small container, no ZooKeeper or KRaft quorum to babysit;
- **a cloud option at or near $0** (spec: cost requirement).

## Decision

**NATS JetStream** is the broker.
- **Streams:** one per producing context (`CATALOG` for `catalog.>`, created by the catalog). Consumers own their durable consumers and a `DLQ` stream (`dlq.>`).
- **Deduplication** has two layers:
  1. **Publisher:** every message carries `Nats-Msg-Id` = the CloudEvents `id`, and JetStream drops repeats inside a 2-minute window.
  2. **Effect:** every consumer writes the message id to an `inbox` table in the same transaction as its effect. This is the layer that guarantees exactly-once *effects* over any time span.
- **Consumers** are durable pull consumers with explicit ack, `MaxDeliver=5` and backoff (1 s, 5 s, 15 s, 30 s). A message that can never succeed (contract violation) is dead-lettered on the first attempt. A transient failure is dead-lettered after the fifth attempt.

Kafka was rejected: it is heavier to run locally, and nothing in this system needs log compaction or partitions at this scale. RabbitMQ was rejected because NATS has publisher dedup built in and a lighter footprint.

## GCP options (list prices, checked 2026-11-29; re-check in phase 9)

| Option | Cost | Trade-offs |
|---|---|---|
| **NATS on a Compute Engine `e2-micro`** | The always-free tier includes 1 non-preemptible `e2-micro` per month in eligible US regions ([free tier](https://docs.cloud.google.com/free)). **To verify:** the free persistent-disk allowance, and egress. | Same broker and code as local. Single node, so no HA: acceptable for a portfolio project, and JetStream state survives restarts on the disk. Cloud Run must reach the VM over the VPC (check that Direct VPC egress adds no cost). |
| Google Pub/Sub | First 10 GiB of throughput per month free; then $40/TiB; retained messages $0.27/GiB-month ([pricing](https://cloud.google.com/pubsub/pricing)) | Fully managed and HA. But it has no `Nats-Msg-Id` equivalent: the inbox already covers dedup, and the outbox relay would publish through a second `Publisher` adapter. |
| Self-hosted NATS on GKE | A cluster costs money even when idle | Rejected for cost |

**Proposal:** NATS on the free `e2-micro` in the chosen US region, provisioned by Terraform in phase 9, with Pub/Sub as the fallback if the free-tier details do not hold. The code already has the seams for that swap:
- the catalog relay depends on a `Publisher` interface;
- the inventory `Processor` is transport-free (`Process(body) → Ack | Retry | Poison`).

So moving to Pub/Sub means one adapter per side, not a rewrite.

## Consequences

- At-least-once delivery is the contract. Every consumer must be idempotent through an inbox, and that is enforced by integration tests that deliver the same message twice and ten times concurrently.
- Trace context crosses the broker in message headers (`traceparent`). NATS header names are case-sensitive, so consumers read them case-insensitively.
- The local stack gains one container (`nats:2.15.2-alpine`, JetStream on a volume).
