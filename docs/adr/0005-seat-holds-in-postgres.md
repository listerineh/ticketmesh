# ADR 0005 — Seat holds live in Postgres; Redis only if load tests prove the need

- Status: accepted
- Date: 2026-11-29

## Context

A hold reserves seats for a buyer for a few minutes while they pay. The invariant is absolute: **a seat is never in two active holds and never sold twice**, even under a flash sale where hundreds of buyers hit the same seat at once.

The original plan used Redis (`SET NX PX` per seat) for holds, with Postgres behind it. That means two stores that must agree, and Memorystore on GCP has no free tier (spec: cost requirement).

## Decision

**Postgres alone enforces the invariant**, in one transaction per hold:

1. Claim the idempotency key: `INSERT … ON CONFLICT (buyer_id, idempotency_key) DO NOTHING`. A retry with the same key returns the original hold. The same key with a different request is a 422.
2. Lock the requested seats **in seat_id order** (`SELECT … ORDER BY seat_id FOR UPDATE`). Without a fixed order, buyers requesting `{1,2}` and `{2,1}` can deadlock.
3. Take them with one conditional statement:
   ```sql
   UPDATE seats SET status='held', hold_id=$1, held_until=$2
   WHERE event_id=$3 AND seat_id = ANY($4)
     AND (status='available' OR (status='held' AND held_until < $now))
   RETURNING seat_id
   ```
   If fewer rows come back than were requested, the transaction rolls back (all or nothing) and the 409 lists the missing seats.

Expiry needs no timer for correctness. A seat whose `held_until` has passed matches the `WHERE` again at once. A sweeper (`FOR UPDATE SKIP LOCKED`, safe to run in every replica) only tidies hold statuses and the counts.

`Confirm` sells only while the hold still owns every seat. A lapsed hold may have lost a seat to another buyer, and then confirming fails instead of selling the seat twice.

The time is passed in by the application (`now`), not read from `now()` in SQL. That makes expiry testable with an injected clock.

## Why not Redis now

- **Correctness needs one source of truth.** A Redis gate in front would be an optimisation: fail fast before touching Postgres. It is not a guarantee, and it brings dual-write repair paths, such as Redis says held but Postgres rolled back.
- **Cost.** Memorystore has no free tier. Adding it should be justified by a measurement, not a guess.
- **Measure first.** Phase 8's k6 load test on the hold path records Postgres throughput and p99 under contention in `verified-facts.md`. Redis comes in, with its own cost note in this ADR, only if those numbers show Postgres as the bottleneck.

## Measured: the decision stands (phase 8c, 2026-11-29)

`make load` (k6 1.8.2, `load/holds.js`) through the real path, gateway → inventory sidecar (JWT check) → inventory → Postgres, with only the per-IP rate limit turned off. Docker Desktop on one laptop (darwin/arm64), every service in it at once:

| Scenario | Result |
|---|---|
| Flash sale: 500 buyers, 100 hot seats, 5 per seat, all at once | exactly **100 holds and 400 conflicts**, nothing else |
| 200 holds/s for 60 s (the rule below) | hold **p99 3.59 ms** (p95 2.04 ms, max 44 ms), **0 errors** in 24,002 requests |
| Ramp 200 → 600 holds/s, then 600/s for 30 s | sustained; whole run p99 21.2 ms, 0 failed requests out of 109,497 |

At about 400 holds/s, CPU per container: inventory sidecar 26%, **Postgres 21%**, inventory 20%, gateway 16%. Nothing saturated, and Postgres was not the busiest piece: verifying the JWT in the sidecar costs more than taking the row locks.

The rule agreed before measuring was: no Redis in front of the holds while, at 200 holds/s sustained, the hold p99 stays under 300 ms and 5xx under 0.1%. It holds with two orders of magnitude to spare, so **Redis stays out**. Memorystore's cost (no free tier) is not justified.

Caveats, so the number is not over-read:

- this is a laptop, not the deployed database. On GCP, Postgres runs on a free `e2-micro` (2 shared vCPUs, 1 GB, [ADR 0009](0009-gcp-cloud-run-and-pubsub.md)), far smaller than this laptop: rerun the test there before a real sale, and revisit this ADR if it misses the rule;
- one event, 5,100 seats; the slo and ramp scenarios hold and release random floor seats, so contention there is low by design (the flash scenario is the contention test);
- the k6 client ran on the same machine and used about 11% CPU.

Revisit when a measurement on the target infrastructure misses the same rule.

## Consequences

- The oversell proof is a set of tests, not an argument:
  - 200 concurrent buyers on one seat → exactly 1 hold;
  - 50 buyers on random overlapping 3-seat sets → no seat in two active holds and no deadlock, checked by an invariant query;
  - 20 real buyers through the gateway → one 201 and nineteen 409s.
- Hot seats serialise on their row lock. This is intended: a flash sale on one seat has exactly one winner, and the others get a fast 409.
- gRPC `Hold/Confirm/Release` for service callers arrives in phase 6 together with its first client (orders), on top of the same store methods.
