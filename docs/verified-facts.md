# Verified facts

Only numbers produced by a command in this repo go here, with date, machine and command. Nothing below is an estimate.

## Measured

- 2026-11-28, darwin/arm64, Docker Desktop, `mongo:8.0.4`: `make e2e` built both images, brought the stack to healthy (gateway healthy after 16.9 s, cold pull included), and passed 4 e2e tests (6 cases) through the gateway:
  - create, read and duplicate-slug 409;
  - keyset pagination with no duplicates;
  - error envelopes from gateway and catalog;
  - gateway readiness.
- 2026-11-29, darwin/arm64, Docker Desktop: phase 2 `make e2e` brought 7 containers to healthy and passed 6 e2e tests through the gateway. The stack was `otel/opentelemetry-collector-contrib:0.165.0`, `jaegertracing/jaeger:2.23.0`, `prom/prometheus:v3.16.0` and `grafana/grafana:13.3.0`. The 2 new tests prove:
  - the `X-Trace-Id` the gateway returns finds one trace in Jaeger, with spans from `gateway`, from `catalog`, and a MongoDB span under `catalog`. It appeared in Jaeger 6.05 s after the request: batch export delay, not request latency;
  - `http.server.request.duration` series reach Prometheus for both `gateway` and `catalog`, through the collector.

- 2026-11-29, darwin/arm64, Docker Desktop: phase 3 `make e2e` brought 18 containers to healthy. That count includes `auth-keygen` exiting successfully and `postgres:17.6-alpine` for auth. It passed 11 e2e tests (21 cases) through the gateway. On `POST /v1/events`:
  - 401 with no token, with spoofed `X-User-*` headers, with an `alg=none` forgery, and with a payload tampered after signing; 401 responses carry `WWW-Authenticate`;
  - 403 `insufficient_role` for a buyer;
  - 201 for the seeded organizer, with `createdBy` equal to the token `sub`.

  Also:
  - `GET /v1/events` stays public;
  - a wrong password and an unknown user both get 401 `invalid_credentials`;
  - tokens carry `iss`, `aud` and `jti` and live 900 s;
  - JWKS has no private members;
  - the Jaeger trace now includes `catalog-sidecar`.
- 2026-11-29, darwin/arm64, `postgres:17.6-alpine` in Docker Desktop: `make test-identity-it` passed:
  - 5 concurrent migrators applied exactly 1 migration in total;
  - 20 concurrent registrations of one email, alternating case, gave 1 success and 19 `ErrEmailTaken`;
  - upsert resets password and roles.

- 2026-11-29, darwin/arm64, Docker Desktop, `nats:2.15.2-alpine` (JetStream), `mongo:8.0.4` as a single-node replica set, `postgres:17.6-alpine`: phase 4 `make down && make e2e` brought 18 containers to healthy and passed 13 e2e tests (24 cases). New in this phase:
  - publishing an event through the gateway materialised all 40 seats in inventory over JetStream;
  - in this single run the seats were readable 22 ms after the publish response. That is one observation, not a latency benchmark. **Correction (2026-11-29):** later runs logged 5 ms and 1.011 s. The test polls every 1 s, so this number only says whether the first poll already saw the seats; it does not measure pipeline latency. A real measurement belongs to the phase 8 load test;
  - one trace contains the catalog `catalog.event.published publish` (producer) span and the inventory `catalog.event.published process` (consumer) span;
  - a second publish → 409; a buyer publishing → 403.
- 2026-11-29, `make test-catalog-it` (`mongo:8.0.4` replica set): 46 of 46 catalog tests passed, none skipped. The 5 outbox integration tests prove:
  - publish writes status and outbox atomically, and a rejected publish writes neither;
  - 5 concurrent publishes of one event → 1 success, 4 `ConflictError`, 1 outbox row;
  - two relays draining 40 rows publish each exactly once;
  - an expired lease is claimed again.
- 2026-11-29, `make test-inventory-it` (`postgres:17.6-alpine`, `nats:2.15.2-alpine`): every inventory package passed with `-race`. The run did not use `-v`, so CI's skip check is what confirms the JetStream test ran. Those tests cover:
  - the same `Nats-Msg-Id` published twice → 1 message in the stream;
  - the same message delivered twice, and 10 times concurrently → 30 seats, applied once;
  - a contract-violating message → dead-lettered with its reason, without blocking the valid one.

- 2026-11-29, GitHub Actions `ubuntu-latest`, commit `d9815d5`: CI passed all 5 jobs. The `inventory` job runs `go test -v` and fails on any `--- SKIP`, so the JetStream integration test (dedup, inbox, DLQ) ran against real NATS and Postgres there.
- 2026-11-29, darwin/arm64, Docker Desktop: phase 5 `make down && make e2e` passed 15 e2e tests (30 cases) through the gateway. New in this phase:
  - **No oversell, end to end:** 20 registered buyers, each with their own token, raced for one seat through gateway → sidecar → inventory → Postgres. The result was exactly one 201 and nineteen 409s, and the summary showed 1 held and 39 available;
  - a retry with the same `Idempotency-Key` → 200 with `Idempotent-Replayed: true`, same hold;
  - another buyer's GET or DELETE of the hold → 404;
  - the 409 lists exactly the taken seat;
  - release (204) frees the seats;
  - an anonymous caller → 401; an organizer → 403.
- 2026-11-29, `make test-inventory-it` (`postgres:17.6-alpine`): the hold integration suite passed with `-race`. The run did not use `-v`; CI's skip check confirms. It covers:
  - 200 concurrent buyers on one seat → exactly 1 hold and 199 `ErrSeatsUnavailable`;
  - 50 buyers on random overlapping 3-seat sets out of 20 → no error other than unavailable (so no deadlock), and the invariant query finds no seat in two active holds;
  - 10 concurrent retries with one key → 1 hold row;
  - a lapsed hold's seat is reclaimable before any sweep, and the lapsed hold can then no longer be confirmed;
  - the sweep frees only expired holds.

- 2026-11-29, darwin/arm64, Docker Desktop: phase 6a `make down && make e2e` passed 16 e2e tests. New: the `client_credentials` grant through the gateway (HTTP Basic) issues a token with `sub=svc:orders`, `roles=["service"]` and `expires_in=300`; a wrong secret → 401 `invalid_client`. `make test-identity-it` passed, including the clients table (upsert, secret rotation, id check constraint) and 2 migrations applied exactly once across 5 concurrent migrators.

- 2026-11-29, darwin/arm64: phase 6b.
  - **Contract:** `buf lint` (STANDARD) and `buf build` are clean. `buf generate` run twice produced the same code.
  - **Inventory gRPC server** (bufconn, real gRPC client):
    - seats taken → `FAILED_PRECONDITION` with a `PreconditionFailure` naming the seat;
    - invalid input → `INVALID_ARGUMENT` with `BadRequest` field violations;
    - a call without service identity metadata → `PERMISSION_DENIED`.
  - **Sidecar in gRPC mode** (real gRPC client → h2c sidecar → real gRPC server):
    - no token → `Unauthenticated`; buyer token → `PermissionDenied`, and neither call reached the upstream;
    - service token → `SERVING` through the proxy, so body and trailers survive h2c reverse proxying;
    - the upstream saw only `x-user-id=svc:orders` (a spoofed value was dropped) and no `authorization`.
  - `make test-inventory-it` passed, including hold pricing (currency, total, the same total on replay).
  - `make down && make e2e` passed 16 e2e tests with the gRPC listeners running.

- 2026-11-29, darwin/arm64, Python 3.12.11, `postgres:17.6-alpine`: phase 6c `make test-orders-it` passed 44 of 44 orders tests, none skipped (`-rs`). That includes the 6 wire tests against a real grpc.aio server and 7 integration tests:
  - 50 concurrent identical requests (same buyer and key) → 1 order row and 1 outbox row; every inventory call used the same derived key `order-<id>`;
  - an inventory outage leaves the order `pending`, and the retry with the same key resumes the same order with the same hold key;
  - unavailable seats reject the order once; a retry returns the same rejection without calling inventory again, and no event is emitted;
  - a key reused for a different request → `IdempotencyKeyReusedError`;
  - two relays draining 40 rows publish each exactly once; a failed publish leaves the row for retry;
  - `alembic upgrade head` run twice is a no-op the second time.

  The gRPC client reads `PreconditionFailure` details, refreshes a rejected token once, and treats a second rejection as a configuration error. 50 concurrent token requests made 1 call to auth. `ruff` and `mypy --strict` are clean. OSV reports no known vulnerabilities in the 75 locked packages.

- 2026-11-29, GitHub Actions, commit `e47c049`: CI passed all 6 jobs, including the new `contracts` job. `buf generate` in CI produced byte-identical Go stubs to the ones generated on the developer machine.
- 2026-11-29, darwin/arm64, Docker Desktop: phase 6 `make down && make e2e` brought 21 services to healthy and passed 18 e2e tests through the gateway. New in this phase:
  - a buyer's order → `awaiting_payment` with total 10000 USD, and the hold is visible in inventory;
  - a retry → 200 with the same order and the same hold;
  - only the buyer can read the order;
  - a taken seat → 409 `rejected` with `unavailableSeats`; an organizer → 403;
  - **one trace** includes spans from gateway, orders-sidecar, orders, inventory-sidecar and inventory: the gRPC `ticketmesh.inventory.v1.InventoryService/HoldSeats` server span and the `orders.order.placed publish` relay span;
  - **20 concurrent identical checkouts** through the whole stack → exactly one 201 and nineteen 200s, one order, one held seat.

- 2026-11-29, darwin/arm64, Python 3.12.11, `postgres:17.6-alpine`: phase 7a `make test-payments-it` passed 38 of 38 payments tests, none skipped (`-rs`). The 9 integration tests show:
  - **50 concurrent deliveries of one `orders.order.placed`** → 1 payment row and 1 outbox event; exactly one delivery is not a duplicate;
  - a redelivery of the same message never reaches the provider again (1 provider call in total);
  - a second, different event for the same order → no second payment and no second event; both message ids are in the inbox;
  - `tok_declined` → `failed`/`declined`, no token → `failed`/`invalid_token`, each with one `payments.payment.failed` event;
  - `tok_flaky` → `RETRY` on attempts 1 and 2 with nothing written (no inbox row, no payment), then `succeeded` on attempt 3;
  - a refund moves `succeeded` → `refunded` once; the same message again and a second refund request are both duplicates, and the outbox holds exactly `succeeded`, `refunded`;
  - refunds for an unknown payment, a failed payment, or a different amount are poison, and the payment is unchanged.

  The consumer dead-letters poison and the fifth failed delivery to `dlq.<durable>.<subject>` without `Nats-Msg-Id`, and naks instead of losing the message when the DLQ publish fails. `ruff` and `mypy --strict` are clean. `pip-audit` 2.10.1 reports no known vulnerabilities in the locked dependencies.
- 2026-11-29, `postgres:17.6-alpine`: `make test-orders-it` failed once on "50 concurrent identical requests": one order, but no response reported `created`. Cause: when a retry with the same key finished before the request that inserted the order, both returned `created=False`. After the fix, `make test-orders-it` passed 49 of 49, including a deterministic test that forces that order (creator's inventory call 200 ms, retry's 0 ms). The failing run before the fix was the intermittent one; the deterministic test was not observed failing.
- 2026-11-29, darwin/arm64, Python 3.12.11, `postgres:17.6-alpine`: phase 7b `make test-orders-it` passed 81 of 81 orders tests, none skipped (`-rs`). The 9 saga integration tests show:
  - `payments.payment.succeeded` → ConfirmHold → `paid`; a redelivery is a duplicate and does not reach inventory;
  - **20 concurrent deliveries of one succeeded event** → 1 ConfirmHold call, 1 non-duplicate result, order `paid`;
  - a lapsed hold (ConfirmHold says the seats are gone) → `refunding` with exactly one `orders.refund.requested` (amount 5000, reason `hold_lapsed`); then `payments.payment.refunded` → `refunded`, and its redelivery is a duplicate;
  - `payments.payment.failed` → ReleaseHold → `cancelled` with the reason, and no confirm;
  - inventory down → `RETRY` with nothing written (no inbox row, order still `awaiting_payment`); the redelivery then pays;
  - unknown order, wrong amount, and "failed" for a paid order are poison; the paid order is unchanged;
  - the sweeper expires only orders past `hold_expires_at` + grace and releases their holds; a late success on an expired order → `refunding` without trying to confirm; a late failure is a no-op;
  - **while ConfirmHold is in flight (row locked), the sweeper skips that order** (0 expired); the payment then completes as `paid` and nothing is released.

  Unit tests cover ConfirmHold's non-idempotency: FAILED_PRECONDITION followed by GetHold `CONFIRMED` is success; `EXPIRED` or `RELEASED` means the hold lapsed.
- 2026-11-29, darwin/arm64, Docker Desktop: phase 7 `make e2e` brought 20 containers up (payments and its database added; 19 healthy, auth-keygen exited as designed) and passed 19 e2e tests through the gateway. New in this phase:
  - `TestPaymentSaga`, four parallel buyers, each with their own token:
    - `tok_ok` → `paid` with a `paymentId`;
    - `tok_declined` → `cancelled`, reason `declined`;
    - no token → `cancelled`, reason `invalid_token`;
    - `tok_flaky` → `paid` after two redeliveries, in 7.19 s (backoff 1 s + 5 s); the other three settled in 1.13 s, bounded by the 1 s poll of the test;
  - afterwards inventory shows exactly 2 seats sold and 0 held: the declined and token-less holds were released;
  - **one trace** for a checkout includes the spans `payments orders.order.placed process`, `payments payments.payment.succeeded publish` and `orders payments.payment.succeeded process`: gateway → orders → inventory gRPC → NATS → payments → NATS → orders.

  The first run failed before any saga logic ran: the test asked for row-C seats that the e2e seat map does not have (rows A and B only), and orders correctly answered 409 `seats_unavailable`.
- 2026-11-29: the predicted CI failure for `cec11d6` did not happen. The Compose healthcheck probes `/healthz`, not `/readyz`, and that e2e job was cancelled when `9bd2780` was pushed. The readiness fix (`88584ac`, `9bd2780`) matters for orchestrators that use `/readyz`, not for Compose.
- 2026-11-29, darwin/arm64, Node 22, `mongo:8.0.4`: phase 8a `make test-notifier-it` passed 32 of 32 notifier tests, none skipped. They show:
  - **20 concurrent deliveries of one order outcome event** → exactly 1 notification (the notification `_id` is the event id: effect and dedup in one insert);
  - **20 concurrent upgrades with one ticket** → exactly 1 redeems it (`findOneAndDelete`); an expired ticket is refused before the TTL monitor deletes it; only the SHA-256 of a ticket is stored;
  - over real WebSockets on loopback: a valid ticket gets `ready` and then only its own buyer's notifications; a ticket works once; missing, malformed or expired tickets get 401 before the upgrade; a sixth socket for one buyer is closed with 1008; shutdown closes sockets with 1001;
  - the shared examples of the four `orders.order.*` outcome events parse, and drifted fields are poison.

  `@fastify/websocket` 11.3.7's `injectWS` sends `Sec-WebSocket-Version` as a number, and `ws` 8.23 answers 400 to that. Browsers send a string, so the tests use real sockets instead.
- 2026-11-29, darwin/arm64, Docker Desktop: phase 8a `make e2e` brought 22 containers up (notifier and its sidecar added; 21 healthy, auth-keygen exited as designed) and passed 20 e2e tests. `TestNotificationsOverWebSocket`:
  - the upgrade crosses gateway → notifier-sidecar → notifier: 101 with a valid `Sec-WebSocket-Accept`, checked by a hand-written RFC 6455 client (the e2e module has no dependencies);
  - a `tok_ok` order → `paid` pushed to the buyer's socket 0.56 s after it was placed; a `tok_declined` order → `cancelled` with reason `declined` in 0.77 s;
  - the history lists both, newest first; another buyer's history is empty;
  - a reused ticket, an upgrade without a ticket and a ticket request without a token → 401; an organizer asking for a ticket → 403.
- 2026-11-29: `npm audit --omit=dev` in notifier reports 2 moderate advisories (`minimatch`, through `@fastify/otel`), the same as catalog. The CI gate is `--audit-level=high`, so it passes; the only fix npm offers is a breaking downgrade of `@fastify/otel`.
- 2026-11-29, darwin/arm64, Go 1.27.4, `go test -race`: phase 8b gateway resilience, unit and integration (real upstreams via httptest):
  - **rate limit:** 200 concurrent requests against a bucket of 50 → exactly 50 allowed; refill is exact with an injected clock (a refused request is told 500 ms at 2 tokens/s); writes and reads have separate buckets; probes are never limited; past 100k tracked IPs the table fails open;
  - **client IP:** an untrusted peer cannot claim another address through `X-Forwarded-For`; behind a trusted load balancer the right-most untrusted hop is used and a forged left part is ignored;
  - **circuit breaker:** 5 upstream 500s trip it (MinRequests 5, ratio 0.5); then 20 more requests reach the upstream **0 times** (503 `upstream_circuit_open`, `Retry-After: 1`); after OpenFor one probe passes and closes it. 20 upstream 409s never trip it; 50 ignored results (client hung up) do not count;
  - **deadline:** an upstream that would take 2 s gets 504 at the 100 ms deadline; a client-supplied `X-Request-Deadline` is replaced; WebSocket upgrades get none; the sidecar answers 504 without calling the service when the deadline has passed and forwards the header otherwise.
- 2026-11-29, `postgres:17.6-alpine`: `make test-orders-it` passed 92 of 92. The gRPC timeout to inventory is the smaller of 2 s and the request's remaining time; with the deadline already passed, inventory is not called at all.
- 2026-11-29, darwin/arm64, Docker Desktop: phase 8b `make e2e` passed 21 tests. `TestRateLimitThroughTheGateway`: **400 writes in one burst from one client → 190 passed, 210 got 429** with a usable `Retry-After` (Compose: 100 writes/s, burst 200; earlier tests had spent part of the bucket). Reads still passed right after. The breaker and the deadline have no e2e: they need a failing or slow service mid-test.
- 2026-11-29, darwin/arm64, Docker Desktop, k6 1.8.2: phase 8c `make load` (gateway → inventory sidecar → inventory → Postgres; per-IP rate limit off, everything else as deployed). All thresholds passed:
  - **flash sale**, 500 buyers at once on 100 hot seats (5 per seat): exactly **100 holds created, 400 conflicts (409), 0 other answers**;
  - **200 holds/s for 60 s:** hold p50 1.23 ms, p95 2.04 ms, **p99 3.59 ms**, max 44.15 ms; 0 failed out of 24,002 requests;
  - **ramp 200 → 600 holds/s** (each iteration holds a random seat among 5,000 and releases it): sustained, 0 failed requests out of 109,497 in the whole run; whole-run p50 0.98 ms, p99 21.21 ms, max 106 ms; 558 requests/s on average;
  - `docker stats` at ~400 holds/s: inventory-sidecar 26%, inventory-db 21%, inventory 20%, gateway 16%, k6 11% CPU. No container saturated.

  ADR 0005's rule (Redis only if p99 ≥ 300 ms or 5xx ≥ 0.1% at 200 holds/s) is met with a wide margin: **no Redis**. These are laptop numbers, not Cloud SQL ones.

  Two earlier runs reported 4 "other" answers in the flash scenario. They were **401s caused by the test, not the system**: k6 numbers VUs across all scenarios, so 4 flash VUs had ids above 500 and no token (`Bearer undefined`, rejected by the sidecar as malformed). The script now picks the buyer by the scenario's iteration number.
- 2026-11-29: one `make e2e` run in phase 9a failed with a 500 on "a taken seat rejects another buyer's order". orders' gRPC client saw `UNKNOWN: Stream removed (Data frame with END_STREAM flag received)` from `HoldSeats`; the inventory sidecar logged no error. It was a race in the gRPC sidecar since phase 6, not a phase 9 change: with `FlushInterval = -1`, `httputil.ReverseProxy` starts a timer that flushes the headers at once on another goroutine. A trailers-only gRPC error (one HEADERS frame with `grpc-status` and `END_STREAM`, no body) could go out as HEADERS without `END_STREAM`, then an empty DATA frame with `END_STREAM` and no trailers. The sidecar now ignores flushes until the first body byte; a unit test pins that. The next `make e2e` passed 21 of 21. One green run does not prove a rare race gone: the guarantee comes from the unit test.
- 2026-11-29, `postgres:17.6-alpine`: phase 9a-2 (orders and payments on Pub/Sub push, NATS still the default) passed `make test-orders-it` 105 of 105 and `make test-payments-it` 51 of 51, none skipped, plus `make e2e` 21 of 21 in NATS mode. The Pub/Sub transport is covered by unit tests with captured HTTP (REST publish with a cached metadata-server token, the emulator without auth, push → 204 / 503 / 422, Google-only routes, the tick); no Pub/Sub emulator or GCP project has been used yet.
- 2026-11-29: phase 9a-3 (catalog, notifier and inventory on Pub/Sub push or tick, NATS still the default) passed `make e2e` 21 of 21 in NATS mode, after `make down`. Unit tests: catalog 44, notifier 33, inventory `go test -race ./...` green. The notifier push route needs its own 64 KiB `bodyLimit` (the app-wide 1 KiB answered 413, which the error handler turned into 500 until it passed Fastify 4xx through). No Pub/Sub emulator or GCP project has been used yet.
- 2026-11-29, Terraform 1.17.2, hashicorp/google 8.11.0, hashicorp/random 3.9.1: phase 9b-1 (`infra/terraform`: state bootstrap, `network`, `data` with the Postgres e2-micro) passed `make tf-check`: `fmt -check`, `validate` in 4 directories, tflint (built-in recommended preset) and `trivy config` with 0 misconfigurations (every ignore states its cost reason), and `terraform test` on a mock Google provider: network 4 of 4, data 7 of 7. Nothing has been planned or applied against a real project yet.
- 2026-11-29, same toolchain: phase 9b-2a (`modules/service`, Cloud Run with the sidecar as ingress) passed `make tf-check` in 5 directories; `terraform test` on a mock provider: network 4, data 7, service 7 of 7. Not planned against a real project.
- 2026-11-29, same toolchain: phase 9b-2b (`modules/messaging`: Pub/Sub topics, filtered push subscriptions with OIDC, 5 attempts then dead letter, Cloud Scheduler ticks capped at the 3 free jobs) passed `make tf-check` in 6 directories; `terraform test` on a mock provider: network 4, data 7, service 7, messaging 8 of 8. Not planned against a real project.
- 2026-11-29, Terraform 1.17.2, google 8.11.0, random 3.9.1, tls 4.4.2: phase 9b-2c (`prod` wiring: seven Cloud Run services, Pub/Sub routing, three Scheduler ticks, Firestore Enterprise, image registry, auth secrets) passed `make tf-check`; `terraform test` on a mock provider: network 4, data 7, service 8, messaging 8, prod 5 of 5. Not planned against a real project: trusted proxies on Cloud Run, Firestore logical databases and the MONGODB-OIDC connection are unverified.
- 2026-11-29, GitHub Actions, commit `121d48f`: the new orders job failed in `pip-audit`. The cause was not a vulnerability: `--disable-pip` refuses an unhashed requirements file. Exporting the lock with hashes (`a99b536`) passes locally with no known vulnerabilities.
- 2026-11-30, laptop, Compose (`make load-availability`, k6 1.8.2, rate limits off): phase 12's seat-map read, `GET /v1/inventory/events/{id}/availability`, on a 2,000-seat event (40 rows × 50) with one standing zone, created and published through the API as `catalog.event.published.v2`:
  - **200 reads/s for 60 s:** 12,001 reads, p50 2.13 ms, p95 3.24 ms, **p99 4.08 ms**, max 9.45 ms; 0 failed; every answer carried all 2,000 seats and the zone (check 12,001 of 12,001). Each answer is about 52 KB (619 MB received). Budget: p99 < 100 ms.
  - The first run "passed" with **0 reads**: setup failed (a publish sent `Content-Type: application/json` with no body, which Fastify rejects) and k6 passes thresholds over empty metrics. The script now also requires `count > 11000` reads.
- 2026-11-30: phase 12 slice (a) end to end on Compose: TicketStudio's `npm run seed:sample` created two layout-v2 events through the gateway (catalog accepted blocks and limits, published v2), inventory consumed v2 and materialised them (100 seats + 1 standing zone; 2,000 seats), and TicketStudio's e2e suite passed 40 of 40 against this stack (2 polling tests run on its mock only).

- 2026-12-04, laptop, `make test-orders-it` (Postgres 17.6 in Docker): phase 12's order from a hold (C5) passes all 131 orders tests, none skipped. Against real Postgres: an order from the buyer's own hold makes no new hold and writes one outbox row; its key replays even after the hold was paid or lapsed; someone else's hold is not found, and a lapsed, released or confirmed one is refused; **20 concurrent orders on one hold with 20 different keys → 1 order and 19 `order_in_progress`** (a partial unique index); after a declined card, another card pays the same hold; the saga cancels a declined order from a hold without releasing it.
- 2026-12-04, C5 through the gateway on Compose (orders rebuilt with migration 0004, a fresh event, one buyer, two seats): a `tok_declined` order is placed as `awaiting_payment` (201, 10 ms) and settles `cancelled`; the hold is still `held`. A second order on the same hold with `tok_ok` (201, 16 ms) settles `paid` about 0.8 s later, and the hold becomes `confirmed`. Replaying the same Idempotency-Key gives 200 with the same order. A new order on the paid hold gives 409 `hold_not_active`; an unknown hold and another buyer's hold both give 404 `hold_not_found`. The same day `make e2e` passed in full (33.5 s), so the older order path, where orders places the hold itself, still works. The same checks now live in the e2e suite as `TestOrderFromTheBuyersHold` (`e2e/order_from_hold_test.go`); against this stack it passed in 3.3 s.

- 2026-12-08, laptop, `make test-inventory-it` (Postgres 17.6 and NATS in Docker, `-race`): phase 12's standing places in holds (TicketStudio C4, task d2) pass with every other inventory test. **200 concurrent buyers asking for one place in a 50-place zone → exactly 50 holds and 150 `zone_unavailable`, 0 left**, and the counter always equals capacity less the places in active and confirmed holds. A hold of 2 seats and 3 places is priced as both, replays with the same key, refuses the key for other places, and gives seats and places back once on release; a zone short of places takes nothing, seats included, and says how many are left (an unknown zone has 0); a lapsed hold of places only is never sold: confirming it expires it and returns its places, and sweeping twice returns them once.
- 2026-12-08, laptop, `make test-inventory-it` (Postgres 17.6 and NATS in Docker, `-race`): phase 12's purchase limits at the hold (TicketStudio task d3) pass with every other inventory test. **One account sending 20 holds at once, each with its own key, on a one-per-account event → exactly 1 held, 19 `one_per_account`**; another account is not affected. On a one-per-account event a hold of two tickets is `limit_exceeded` and takes nothing; a replay is not a second hold; after a release the account may hold again, after paying it may not; a lapsed hold not yet swept does not stand in the way (it is expired on the spot and its place returns once, the sweep finds nothing). `maxPerOrder` counts seats and places together (2 + 3 over 4 takes nothing) and is per order, not per account; an event with no limit takes 10 places.
- 2026-12-08, laptop, full Compose stack (`make e2e`, every test passes) and `make test-orders-it` (137 passed, Postgres 17.6): phase 12's places reach orders (TicketStudio task d4). **A hold of 2 seats and 3 places, paid through gateway → orders → payments → inventory: the order totals 2 × 3500 + 3 × 1500, `GET /v1/orders/{id}` returns the zones, the hold is confirmed and the zone stays at 47 of 50.** Through the gateway a zone short of places answers 409 `zone_unavailable` with `available: 1` and takes nothing (the seat in the same request stays free); on a one-per-account event two tickets are 422 `limit_exceeded` with `details.limit`, 10 holds at once from one account give exactly 1, and another account is unaffected. The gateway passes these 4xx through untouched (its breaker counts only 5xx). An order of places only has `seatIds: []`; the `orders.order.*` v1 events carry `zones` only when there are places, and the notifier accepts empty `seatIds` (contracts/README: a looser rule edits v1 once every consumer accepts it).
- 2026-12-08, laptop, fresh Compose stack (`make down && make up`, TicketStudio's `npm run seed:sample`): phase 12's standing places and limits end to end with TicketStudio (its Checkpoint (d)). Its e2e suite passed 47 of 47 against this stack: two places held and paid, a seat and two places held in one hold and paid, 4 seats and 2 places at the 6-per-order limit, a hand-made 7-place POST refused, places held without JavaScript. Hold p95 32 ms over 20 holds; Pay → "Paid" p95 786 ms over 10 pays. Events seeded after migration 0005 store their limit in inventory.
- 2026-12-09, sandbox, no Docker: phase 12's HTTP contract with TicketStudio (task g4). The 18 JSON Schemas in `contracts/http/` compile in ajv 2020 strict, Python `jsonschema` (Draft 2020-12) and `santhosh-tekuri/jsonschema` v6, and every example passes all three. The new contract tests pass in catalog (2), inventory (2), orders (2) and the notifier (3, real sockets on loopback); each fails when its producer is broken on purpose (a field renamed in each service). `contracts/tools/http-compat.mjs` passes a reworded description and a new optional field, and fails a removed file, a removed field, a new required field and a changed enum. Then on the laptop, full Compose stack (`make e2e`, 48.9 s, every test passes): **every JSON answer through the gateway and every message on both sockets validated against `contracts/http`, and all 18 contracts were met** (the run fails otherwise); the live seat map's hold → socket change took 68 µs.
- 2026-12-08, TicketStudio's Checkpoint (e) on this stack: its My tickets page (`/orders`, S7) against the gateway on Compose, 5 of 5 e2e (paid first, a declined order listed as cancelled, a second page by C6's cursor, a running hold with Pay, without JavaScript, another buyer sees none). Slice (f) is planned next: inventory publishes availability deltas with a per-event sequence, and the notifier serves a public channel per event (C3).
- 2026-12-08, TicketStudio's Checkpoint (f) on this stack (C3, the live seat map): a hold on one page shows held on another page's map at **p50 12 ms, p95 18 ms**, max 22 ms over 20 holds and releases (from the hold form's submit, through the BFF, gateway, inventory's commit, NATS and the notifier's public channel). `make test-orders`: 122 passed, 33 skipped.
- 2026-12-08, laptop, `make test-orders-it` (155 passed, Postgres 17.6), full Compose stack (`make e2e`, every test passes) and `make load-orders` (k6 1.8.2, rate limits off): phase 12's buyer's orders, `GET /v1/orders` (C6, TicketStudio e2). **First page of one buyer's 25 orders through gateway → sidecar → orders → Postgres at 100 reads/s for 60 s: 6,001 reads, 0 failures, every answer 20 orders and a cursor; p50 2.96 ms, p95 7.29 ms, p99 23.79 ms, max 120 ms** (the trend includes the setup's 30 requests). Keyset paging on `(created_at, id)` walks the index `orders_buyer_newest` (the test reads it from `EXPLAIN`); an order placed between two pages neither repeats nor skips one; another buyer's orders never show; a tampered cursor is 400 `invalid_cursor` and `limit=51` 400 `validation_failed` through the gateway.
- 2026-12-09, laptop, full Compose stack (`make e2e`, 46.2 s, every test passes), checked in the browser: observability that a person can use. **Grafana 13.3.0 provisions two dashboards (ticketmesh · Services, ticketmesh · Saga and events), every panel has data after one e2e run; Explore opens for the anonymous viewer; the Jaeger data source answers "Data source is working" and the Services dashboard lists the gateway's latest traces.** Jaeger is pinned at 2.20.0: 2.21+ dropped the v1 query API that Grafana's Jaeger data source calls. The Jaeger UI finds `POST /v1/orders` by service and operation; the paid order with a flaky provider is one trace of 77 spans, 6.6 s. Orders and payments now emit `http_server_request_duration_seconds` (stable semconv). The gateway and the sidecars label a WebSocket session `http_upgrade="websocket"`: on the same route `/`, the notifier sidecar's p95 is 9.5 ms for requests and 2.4 s for sockets, which before were one series.
- 2026-12-09, laptop, phase 12's storefront half, at TicketStudio's **Checkpoint F2** (owner's runs): `make test-inventory-it` passes (with the zone race, 200 buyers on 50 places → 50 holds, and the one-per-account hold, 20 concurrent → 1); `make test-orders-it` **157 passed**. TicketStudio's whole e2e against this stack on fresh volumes (`make down`, `make up`, its `npm run seed:sample`): **94 passed**; tap Pay → "Paid" on screen p95 761 ms; a hold shows on another buyer's map p95 16 ms over 20 holds. Found there: the event channel can announce a hold before the hold's HTTP answer reaches the buyer (both after the commit, by different paths); TicketStudio now waits for its own answer (its 5a685e2). Paid seats stay sold across e2e runs, so the stack needs fresh volumes every few runs. The k6 checks for this phase's paths were measured earlier and not repeated: `make load-availability` (2026-11-30), `make load-orders` and `make load-live` (2026-12-08).

## Facts about the code (not performance claims)

- 2026-11-28, Go 1.27.4, darwin/arm64: the gateway unit suite passes with `-race`. It covers config, routing, proxy errors, middleware, readiness, and graceful shutdown with an in-flight request.
- 2026-11-29, Go 1.27.4, otelhttp v0.72.0, otel v1.47.0: gateway tracing tests pass with `-race`. A client `traceparent` does not become the parent of the server span. It is kept as a link, and the upstream receives the gateway's trace. The span name is the route prefix. Probes produce no spans, and `trace_id` / `span_id` appear in logs only inside a span.
- 2026-11-29, Node 22.13.1, darwin/arm64, `mongo:8.0.4` in Docker Desktop: `make test-catalog-it` passed all 26 catalog tests, 4 of them integration against real MongoDB, with none skipped. Those 4 prove:
  - BSON dates round-trip;
  - 10 concurrent creates with one slug give exactly 1 success and 9 `ConflictError`;
  - keyset pagination covers ties on `startsAt`;
  - the status query uses the `status_startsAt` index.

- 2026-11-29, Go 1.27.4: the `identity/internal/token` suite rejects every case with the expected error:
  - `alg=none`, with and without a signature;
  - HS256 signed with the RSA public key as the HMAC secret;
  - lowercase `rs256`;
  - an unknown kid;
  - a valid signature from another key that claims our kid;
  - a payload swapped after signing;
  - expired beyond the 30 s leeway, not yet valid, wrong issuer, wrong audience, missing subject;
  - 1024-bit keys, for signing and in JWKS.

  A token signed before a key rotation still verifies after it.
- 2026-11-29: 100 lookups of unknown kids within 30 s cause exactly 1 JWKS fetch from the sidecar cache.
- 2026-11-29: `golang.org/x/net` v0.59.0 → v0.62.0 in the gateway after `govulncheck` failed CI. The findings were GO-2026-6603, 6610, 6611, 6612 and 6617, reachable through the OTLP gRPC exporters. OSV lists no vulnerabilities for v0.62.0.

- 2026-11-29: the inventory contract test caught a real consumer bug before it shipped: `DecodeEventPublished` accepted `currency: "usd"`, which the schema forbids. It now validates currency, slug, content type and timestamps.
- 2026-11-29: OSV reported `golang.org/x/crypto` v0.57.0 (GO-2026-5932) and `github.com/klauspost/compress` v1.20.0 (GO-2026-6865, via nats.go) in inventory. After bumping to v0.59.0 and v1.20.2 (and `x/net` to v0.62.0), all 37 modules in `inventory/go.mod` have no known vulnerabilities in OSV.

- 2026-12-08, darwin/arm64, Docker Desktop, TicketStudio's task f3: **an event's public live channel**, `GET /v1/notifications/events/{eventId}/ws`, through gateway → notifier sidecar → notifier.
  - `TestLiveAvailabilityThroughTheGateway` passes: an upgrade with no token and no ticket gets 101; a hold reaches the socket numbered C2's `seq` + 1, **2.7 ms after the hold answered**, and its release + 2; a 5th channel from one client on one event is 429, an id that is not a UUID 400, both before the upgrade.
  - The first `make e2e` failed with 404: the notifier container still ran the previous image after `up --build`. `docker compose up -d --build --force-recreate` fixed it; the code was not at fault.
  - `make load-live` (k6 1.8.2): **500 anonymous sockets** on one event for 60 s while one buyer held and released a seat 10 times a second (300 changes). All thresholds passed: **150,000 of 150,000 changes received, 0 gaps in `seq`**, 501 sockets opened. Hold or release sent → change on a socket: **p50 9 ms, p95 18 ms, p99 23 ms, max 48 ms**. Upgrades took p95 258 ms while all 500 opened at once; holds and releases p99 15.2 ms, 0 failed of 307 requests.
  - `make tf-check` passes with the `inventory` topic, the `notifier-availability` push subscription and inventory as that topic's only publisher: fmt, validate, tflint, trivy (0 misconfigurations) and 32 Terraform tests (prod 5, messaging 8, service 8, data 7, network 4). Not applied to GCP.

- 2026-12-08, darwin/arm64, Docker Desktop, TicketStudio's task f2: **inventory numbers each change to an event's seats and zones** (`event_inventory.availability_seq`, bumped as each transaction's last statement) and publishes it after commit on core NATS (`inventory.availability.changed` v1).
  - `make test-inventory-it` (Postgres 17.6, NATS 2.15.2, `-race`): every inventory package passes, including 20 concurrent holds on one event → **seq 1 to 20, once each**, a refused hold taking no number; hold, release, confirm and sweep each passing on exactly what they changed; C2's state equal to the changes applied up to its `seq`.
  - `make load`, same script and laptop as phase 8c, **every hold on one event** (the worst case: they all take the same counter row at commit). All thresholds passed; flash sale 100 created, 400 conflicts, 0 other; 0 failed of 109,485 requests (558 a second).
  - **200 holds/s for 60 s:** p50 1.30 ms, **p95 2.88 ms, p99 18.05 ms**, max 286.61 ms. Phase 8c without the counter: p50 1.23, p95 2.04, **p99 3.59**, max 44.15. The tail grew about 5×: holds of one event now queue at commit. Whole run p99 33.8 ms (21.21 before), max 347 ms (106 before).
  - `docker stats` near 400 holds/s: inventory-db 31.5% CPU (21% before), inventory-sidecar 24%, inventory 19%, gateway 17%. No container saturated. 0 "not published" warnings in inventory's log.
  - Still far inside ADR 0005's rule (p99 < 300 ms at 200 holds/s); one laptop run, so the size of the tail is a first number, not a settled one. If it matters on Cloud SQL: number changes per section instead of per event, or bump in a short transaction of its own after commit.

- 2026-12-09, darwin/arm64, Docker Desktop, **phase 11 (TicketStudio F3 slice a): businesses, roles and refresh tokens**.
  - `make test-identity-it` (Postgres 17.6, `-race`): every identity package passes, including the refresh store (concurrent spends of one token take turns on a row lock; a late reuse revokes the family) and the dev seed that makes the organizer a business member twice without a second business.
  - `make test-catalog-it` (MongoDB 8.0.4): **79 of 79**. The owning business is stored on the event and never returned; a publish by another business leaves no outbox message.
  - `make e2e` on fresh volumes: every test passes, among them `TestAdminCreatesABusiness`, `TestRefreshTokensThroughGateway` (a spent token reused after the 5 s grace window revokes the family; the test waits 6 s) and `TestBusinessesOwnTheirEvents` (the owner publishes; a rival business, the seeded organizer's business and a buyer cannot). `TestContractRoutes` found no contract left unmet.
  - TicketStudio against this stack (`E2E_GATEWAY=real`): **98 passed**, 2 skipped (mock only). A business made per run through the admin endpoint logs in, lands on the Studio, and keeps its session after losing the access cookie: the BFF trades the refresh token and gets a new one.
  - C8 (`admin.business`) and C9 (`auth.token`) are byte-identical in both repos (`diff -r contracts/http`).
- 2026-12-10, darwin/arm64, Docker Desktop, **TicketStudio F3 slice (b): a business lists its events**.
  - `GET /v1/business/events?limit&cursor` (C11's list, `catalog.business-event-page`): every status, newest first by `createdAt` then id, keyset cursor; only the caller's business. Gateway prefix `/v1/business` → catalog; sidecar policy `GET /v1/business=role:business` (Compose and Terraform).
  - Public reads hide drafts: `GET /v1/events` lists published events only (`?status=draft` is empty), and a draft by id or slug is 404.
  - catalog: `tsc` clean and 76 unit tests pass; three mutations of the new code each failed a test. `make test-catalog-it` (MongoDB 8.0.4) passes after the older tests were made to publish before reading.
  - `make e2e`: every test passes, twice, among them `TestBusinessListsItsEvents` (two businesses each see only their own events, across pages; a buyer gets 403) and `TestContractRoutes` with the new route.
  - TicketStudio against this stack (`E2E_GATEWAY=real`): **101 passed**, 4 skipped (mock only). A draft created through the gateway shows in the Studio as not on sale, then on sale with 220 of 220 left once published.
  - C11's list is byte-identical in both repos (`diff -rq contracts/http` prints nothing).
- 2026-12-10, darwin/arm64, Docker Desktop, **TicketStudio F3 slice (c): a business keeps a venue library** (ticketmesh 3640ff1).
  - `GET/POST /v1/business/venues` and `GET/PUT /v1/business/venues/{id}` (C10, `catalog.venue`, `catalog.venue-page`): venues with up to 10 saved layouts, blocks without prices; `PUT` replaces the venue with the `version` it read (stale 409); another business's venue is 404. Sidecar policy adds `POST` and `PUT /v1/business=role:business` (Compose and Terraform).
  - catalog: 88 unit tests without MongoDB; `make test-catalog-it` **103 of 103**, among them ten concurrent `PUT`s of one version, of which exactly one wins.
  - `make e2e`: every test passes, among them `TestBusinessKeepsItsVenues` (two businesses, create, edit, conflict, another business 404, a buyer 403) and `TestContractRoutes` with the four new routes.
  - TicketStudio against this stack (`E2E_GATEWAY=real`): the venue pages' e2e **6 of 6** (create with a seated section and a standing zone, reload, a second tab's stale save, another business's 404, axe in both languages and themes).
  - C10 is byte-identical in both repos (`diff -rq contracts/http` prints nothing).
  - Checkpoint (c), same day: `make test-catalog-it` passes; `make e2e` passes but for `TestRefreshTokensThroughGateway`, whose last step refreshed "the spent token" and "its successor" in a Go map's random order. With the successor first, that refresh is a fair one (200) and the test failed; it has passed before only by order. The loop now goes in a fixed order (spent token first). TicketStudio against this stack: **109 passed**, 4 skipped (mock only).

## Pending runs

| Metric | Command | Phase |
|---|---|---|
| (none: every metric listed in the plan has been measured) | | |
- 2026-12-10, **TicketStudio F3 slice (d), task d2: drafts in catalog**, sandbox checks: catalog **97 unit tests** pass (`tsc` clean; 9 new in `drafts.test.ts`, one more in `http-contract.test.ts`), the e2e package vets. New: a partial draft (`POST /v1/events` with details only), `GET /v1/business/events/{id}`, `PATCH /v1/events/{id}` (merge patch at `version`: 409 `version_conflict`, 409 `event_not_draft`, 404 for another business), publish 422 `event_incomplete` with `details.missing`, `description` ≤ 2,000 characters, `venueRef`; every change bumps `version`, and an event stored before slice (d) reads as version 1. Publishing now asks for a purchase limit, so the e2e and k6 events carry `maxPerOrder: 10`. Sidecar: `PATCH /v1/events=role:business` (Compose and Terraform). Contracts copied from TicketStudio (`catalog.event-draft`, `error.event-incomplete`). Owner's runs: `make test-catalog-it` passes (`drafts.integration.test.ts`: ten concurrent patches of one version → one wins); `make e2e` passes once the e2e contract map sends `POST /v1/events`, `GET /v1/business/events/{id}` and `PATCH /v1/events/{id}` to `catalog.event-draft` (`TestBusinessDraftsAnEvent` ok); TicketStudio against this stack: **109 passed**, 4 skipped (mock only).
- 2026-12-10, contracts: `catalog.business-event-page` is v2 since F3 slice (d) (items may be partial drafts with `version`); v1 stays committed and unchanged but for an optional `description`, as the compat check requires. Checks name a later version `name.vN`; the e2e need not meet a version a newer one supersedes. `http-compat.mjs 17e51eb` passes. On the laptop, `make e2e` passes (55.4 s, every current contract met). GitHub CI on `b3e66bd`: `contracts` failed once, as expected, since a push on `main` compares against the push before it (`a773210`, where v1 was broken); every other job passed.
- 2026-12-10, **TicketStudio F3 slice (e), task e1: details stay editable after publishing**, sandbox checks: catalog **103 unit tests** pass (`tsc` clean; in `drafts.test.ts` the old "a published event refuses every patch" test became six: name, date and description change at the event's version, bump it, keep the capacity and show on the public page; a patch naming the layout, the venue, the limits, or details together with the layout is 409 `event_not_draft` and changes nothing; a stale version is 409 `version_conflict`; another business gets 404). The rule lives in one place, `patchAllowed` in `domain.ts`; the Mongo update filters on the status it read, so a publish between the read and the write turns a draft's patch into a version conflict. The new integration test (ten details patches of one published version at once: one wins) and `TestBusinessEditsAPublishedEvent` compile and vet with the local Go 1.27.4 through a temporary modfile; they run on the owner's machine.
- 2026-12-10, e1, owner's runs: `make test-catalog-it` **123 of 123** (the ten details patches of one published version at once: one wins, nine are version conflicts) and `make e2e` passes in 54 s, `TestBusinessEditsAPublishedEvent` included (name, date and description change and the public read shows them; the layout, the venue, the limits and a mix are 409 `event_not_draft`; a stale version is 409; another business gets 404), on Go 1.27.5 images.
- 2026-12-11, **ADR 0011, a lost refresh answer** (TicketStudio's Checkpoint F3, task F3-1), sandbox: auth's `SpendRefresh` answers the same successor after the 5 s grace while that successor has never been used, and revokes the family once it has (the successor's row is locked with the spent one's; a successor not found, after a key rotation, still revokes). `go test ./internal/authapi ./internal/token` pass; the changed unit test fails with the rule taken out (checked). The integration test (`TestRefreshRotationReuseGraceAndExpiry`) and the e2e case (`TestRefreshTokensThroughGateway`) are updated but not run: they need Postgres and the stack (owner).
- 2026-12-11, ADR 0011, owner's runs: `make test-identity-it` passes with `-race` against Postgres 17.6 (the integration test's lost answer, then a copy, included); `make e2e` passes in 55.5 s, its new case `TestRefreshTokensThroughGateway/after_the_grace_window:_a_lost_answer,_then_a_copy` in 6.0 s.
- 2026-12-11, TicketStudio Checkpoint F3, task F3-2, sandbox: `load/studio.js` and `make load-studio` written (50 businesses with 25 drafts each; for 60 s each renews its session and reads its first page of 20 events, twice a second; thresholds refresh p95 ≤ 150 ms, list p95 ≤ 200 ms, no errors, no session lost). Only its syntax is checked here (`node --check`); k6 and the stack are the owner's.
- 2026-12-11, laptop, `make load-studio` (k6 1.8.2, rate limits off; TicketStudio Checkpoint F3, task F3-2, owner's run): 50 businesses for 60 s, 5,850 refreshes and 5,850 first-page reads (about 90 of each a second), every threshold passes. Refresh p95 18.63 ms (p99 26.87, max 46.16); `GET /v1/business/events?limit=20` p95 14.68 ms (p99 24.26, max 43.01); 0 failed requests of 13,051, every page full with a cursor, no session lost.
- 2026-12-11, **TicketStudio's Checkpoint F3 closed, phase 12 with it** (owner's runs): CI green at `a79859a`; the 50 shared HTTP contract files byte-identical with TicketStudio's; TicketStudio's e2e against this stack **124 passed**, 4 mock-only skipped (tap → hold p95 30 ms, tap Pay → "Paid" p95 768 ms, hold → seat held on another map p95 15 ms); `make test-identity-it`, `make e2e` and `make load-studio` passed earlier the same day on code unchanged since. The C4 exports of the context and the calls-and-data view were rendered again (PNG at `-s 3`).
- 2026-12-11, laptop, phase 14's lists by city (TicketStudio F4 task a2, commit `47a10c1`), owner's runs:
  - `make test-catalog-it` (MongoDB 8.0.4, replica set): 157 of 157 pass. The 16 repo integration tests run the same C12 and C13 cases as the memory repo, plus the backfill (a second run updates 0) and the query plan, which picks the index `status_city_startsAt`.
  - `make e2e`: every test passes in 55.6 s, `TestListsByCityThroughGateway` included (two spellings of one city listed soonest first, `GET /v1/events/cities` counting 2, a bad `from` refused with 400).
  - The first `make e2e` failed that test with `Unrecognized key "city"`: Compose had built the new catalog image but kept the container from 12:39 running the old one. `docker compose up -d --build --force-recreate --wait catalog catalog-sidecar` fixed it. A follow-up in `docs/plan.md`.
- 2026-12-13, TicketStudio F4 task a4, sandbox: `load/discovery.js` and `make load-discovery` written (a business publishes 30 events in each of 10 cities; then 200 public reads a second for 60 s: 120 of one city's first page of 24 (C12 with `city`), 40 of every city's (C12), 40 of `GET /v1/events/cities` (C13); thresholds p95 ≤ 150 ms for each, no errors, no dropped iterations). Only its syntax is checked here (`node --check`); k6 and the stack are the owner's.
- 2026-12-14, laptop, `make load-discovery` (k6 1.8.2, rate limits off; TicketStudio F4 task a4, owner's run at `5f77006`): 300 published events in 10 cities, then 60 s at 202.9 requests a second, every threshold passes. One city's first page of 24 (C12 with `city`, 7,201 reads) p95 **3.48 ms** (p99 5.67, max 59.03); every city's first page (C12, 2,401) p95 **4.26 ms** (p99 6.83, max 50.05); the cities on sale (C13, 2,401) p95 **5.23 ms** (p99 7.59, max 50.61). 0 failed requests of 12,606, 0 dropped iterations, every check passed (each by-city page full, with a cursor, of that city; each run city counted at 30 events). The first run (`f344a40`) stopped in setup: the publish call sent a JSON content type with no body, which catalog refuses; fixed in `5f77006`.
- 2026-12-14, laptop, TicketStudio F4 checkpoint (b), a pin on venues and events (owner's runs at `d507e15`, after `make up` and recreating catalog and its sidecar): `make e2e` **passed** in 55.4 s (`TestEventPinThroughGateway` and `TestListsByCityThroughGateway` included; hold → socket 139 µs; seats visible 1.006 s after publish; 400 writes in one burst: 190 passed, 210 got 429); `make test-catalog-it` **164 tests in 17 files** passed against MongoDB 8.0.4 in 2.55 s. TicketStudio's e2e against this stack: 137 passed, 7 skipped (its verified-facts). The b4 run first got 400 `validation_failed`: the catalog container still ran an image from before B14's pin after `make up` (the follow-up in `docs/plan.md`, now ADR 0012's item 10).
- 2026-12-14, laptop (Docker 28.3.0, Compose 2.38.2-desktop.1, macOS arm64), ADR 0012's baseline, task i1 (owner's `make image-report` at `a4ff6dc`): building the stack cold (`--no-cache`, base images already pulled) **52.2 s**; warm with nothing changed **3.1 s**; after a one-line change, gateway (Go) **8.6 s**, catalog (TypeScript) **3.2 s**, orders (Python) **7.1 s**. In CI, the e2e job's "start the stack" step (`docker compose up --build` with no layer cache) took **164 to 188 s** over the last six green runs (`45bffee` to `9d4c7cc`), of a 242 to 267 s job. That first run's image table is not a baseline: with Docker Desktop's containerd store, `.Size` and `docker save` both give compressed content, and each name gets its own manifest, so the six identity images were not seen as one. The script now reads each layer's shipped and unpacked size from `docker save` and matches images by their layers; its sizes come from the next run.
