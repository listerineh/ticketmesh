# ADR 0008 — Notifications over WebSocket, and a gateway that holds up in a flash sale

- Status: accepted
- Date: 2026-11-29

## Context

Phase 8 has two jobs.

1. **Tell the buyer.** When an order is paid, cancelled, expired or refunded, the buyer should know right away, without polling.
2. **Stay up when everyone arrives at once.** A flash sale concentrates traffic on a few routes in a few seconds. One client, or one failing service, must not take the rest down.

There are three constraints:

- the spec's cost rule ($0 where possible; no Memorystore without a measurement, ADR 0005);
- the zero-trust model of ADR 0004 (only the sidecar turns a token into an identity);
- browsers cannot set an `Authorization` header on a WebSocket upgrade.

## Decision

### Order outcomes are events

orders writes one event per final state in the same transaction as the status change (outbox): `orders.order.paid`, `.cancelled`, `.expired` and `.refunded`. `refunding` is not announced, because `refunded` follows it. One subject per state means a consumer filters by subject and never interprets a status field. Each event carries the buyer to notify.

### The notifier

A Node/TypeScript service (Fastify, MongoDB API, same stack as catalog):

- **One durable consumer** (`notifier`) for the four subjects, with the recipe every consumer follows: explicit acks, MaxDeliver 5 with backoff, DLQ.
- **The notification is its own inbox row.** Its `_id` is the event id, so storing it and deduplicating it are one atomic insert. A duplicate-key error means "already seen".
- **Live fan-out on core NATS.** After a new notification is stored, it is published on `notifier.live.<buyerId>`. Every notifier instance subscribes to `notifier.live.*` and pushes to the sockets it holds, so it does not matter which replica a buyer's socket landed on. The live push is at-most-once; `GET /v1/notifications` (history, newest first) is the guarantee.
- **The WebSocket handshake uses a single-use ticket:**
  1. `POST /v1/notifications/ws-ticket` is a normal authenticated request: the sidecar checks the JWT and the `buyer` role. It returns 32 random bytes valid for 30 s. Mongo stores only their SHA-256.
  2. The browser connects to `/v1/notifications/ws?ticket=…`. That route is public at the sidecar, because the ticket is the credential. The notifier redeems the ticket with `findOneAndDelete` **before** the upgrade, so a missing, expired or reused ticket gets a plain 401.
- **Limits:** 5 sockets per buyer, a ping every 25 s (proxies drop silent connections), and close code 1001 on shutdown so clients reconnect elsewhere.

### The gateway

- **Rate limit per client IP**, in memory. It is a token bucket with two classes: writes (POST/DELETE, strict) and reads (lenient). A burst of page views must not spend the budget for placing an order. The gateway answers 429 with `Retry-After` and `RateLimit-*`. The IP is the TCP peer; `X-Forwarded-For` is believed only from configured trusted proxies, and then the right-most untrusted hop is used. The table is bounded (100k IPs, refilled buckets dropped) and fails open when full. *Update: two more classes since, referral visits (phase 15, [ADR 0013](0013-promotions-service.md)) and the payment provider's webhooks (phase 17, [ADR 0016](0016-one-provider-adapter-and-a-stand-in.md)).*
- **Circuit breaker per upstream**, by error rate over a sliding 10 s window. It opens at ≥ 50% failures out of ≥ 20 calls, stays open 5 s (answering 503 at once), and then lets exactly one probe through. Only 5xx, timeouts and connection errors count. A 4xx is the client's fault, and a client that hung up says nothing about the upstream.
- **Request deadline.** Every request gets a budget (10 s), forwarded as `X-Request-Deadline` in Unix ms. The gateway always replaces a client's value. The sidecar answers 504 without calling the service once the deadline has passed. orders sizes its gRPC timeout to inventory as `min(2 s, remaining)`. WebSocket upgrades get no deadline.

## Alternatives considered

- **Rate limit in Redis:** one exact global limit across replicas, but Memorystore has no free tier, and ADR 0005's rule says measure first. With N gateway replicas the in-memory limit is up to N × the configured one. That is acceptable for a limit meant to stop abuse, not to meter billing.
- **Keying the rate limit by JWT subject:** fairer behind a NAT, but the gateway does not verify tokens, so it would read an unverified `sub`. An attacker could then spend someone else's budget.
- **JWT in the WebSocket URL, or in the first frame:** a token in the URL lands in proxy logs and browser history. A first-frame token means the sidecar cannot refuse the upgrade, so the service has to accept unauthenticated sockets.
- **Server-Sent Events instead of WebSocket:** simpler and plain HTTP, with the same `Authorization` problem in browsers. WebSocket also leaves room for client messages later.
- **A breaker that counts consecutive failures:** simpler, but an upstream that fails half the time never trips it.

## Consequences

- The proof, recorded in `verified-facts.md`:
  - **WebSocket e2e:** through gateway → sidecar → notifier, a `tok_ok` order is pushed as `paid` 0.56 s after it was placed, and a declined one as `cancelled` with its reason. A reused ticket, no ticket, and no token are refused.
  - **Notifier tests against MongoDB:** 20 concurrent deliveries of one event make 1 notification; 20 concurrent upgrades with one ticket give 1 socket.
  - **Rate limit:** 400 writes in one burst → 190 passed and 210 got 429; reads were unaffected.
  - **Breaker:** after 5 upstream 500s, 20 more requests reached the upstream 0 times; one probe closed it again.
  - **Deadline:** an upstream that would take 2 s gets 504 at a 100 ms deadline.
  - **Load test (ADR 0005, measured):** 200 holds/s at p99 3.59 ms through all of this.
- **Residual risk: the ticket in traces.** Fastify's logger serializer strips the query string, and the gateway and sidecar log only the path. OpenTelemetry HTTP instrumentation may still record `url.query` on spans. The ticket is single-use and redeemed before the span is exported, so a leaked one is worthless. Still, phase 9 should drop `url.query` in the collector for the `/ws` route.
- **Per-instance state.** The rate limit and the breakers live in each gateway replica. Two replicas each open their own breaker, which is fine: each protects its own callers.
- **Compose limits are generous** (100 writes/s, burst 200 per IP), because locally every request comes from one address. Production values belong in phase 9's configuration, not here. *Update (phase 9): `prod` keeps the same numbers for now. They mean little until `GATEWAY_TRUSTED_PROXIES` is verified behind Cloud Run's front end, which is open in [ADR 0009](0009-gcp-cloud-run-and-pubsub.md).*
- **`injectWS` cannot test this stack:** `@fastify/websocket` 11.3.7 sends `Sec-WebSocket-Version` as a number and `ws` 8.23 answers 400. The notifier tests use real sockets on loopback instead, and the e2e uses a hand-written RFC 6455 client, keeping the e2e module free of dependencies.
- **Cost.** One more small container, a Mongo database on the existing server, and no new paid service.
