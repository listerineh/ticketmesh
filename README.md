# ticketmesh

[![ci](https://github.com/listerineh/ticketmesh/actions/workflows/ci.yml/badge.svg)](https://github.com/listerineh/ticketmesh/actions/workflows/ci.yml)
[![commitlint](https://github.com/listerineh/ticketmesh/actions/workflows/commitlint.yml/badge.svg)](https://github.com/listerineh/ticketmesh/actions/workflows/commitlint.yml)
![Go](https://img.shields.io/badge/Go-1.27-00ADD8?logo=go&logoColor=white)
![Node](https://img.shields.io/badge/Node-22-339933?logo=nodedotjs&logoColor=white)
![Python](https://img.shields.io/badge/Python-3.12-3776AB?logo=python&logoColor=white)
![NATS](https://img.shields.io/badge/NATS-JetStream-27AAE1?logo=natsdotio&logoColor=white)
![gRPC](https://img.shields.io/badge/gRPC-buf-244c5a?logo=grpc&logoColor=white)
![OpenTelemetry](https://img.shields.io/badge/OpenTelemetry-OTLP-425CC7?logo=opentelemetry&logoColor=white)

**English** · [Español](README.es.md)

A distributed ticketing backend for **flash sales**: thousands of buyers compete for the same seats in a short window, and the system must never sell a seat twice.

It is a learning and portfolio project, built from scratch one thin vertical slice at a time. The gateway, the auth service and sidecar, events and sagas, and the observability pipeline are all built here, without frameworks that hide how they work. Every phase runs end to end in Docker Compose and ships with tests against real dependencies.

> **Status:** phases 0–9 and 11–16 are done, and phase 17, real payments, is under way. The stack has:
> - a gateway with rate limiting, circuit breakers and deadlines;
> - the catalog, auth, and observability;
> - roles and business accounts: an admin creates a business, its members alone publish and list its events (drafts stay private to the business), and sessions renew with rotating refresh tokens (phase 11);
> - asynchronous flows over NATS JetStream;
> - seat holds with a tested no-oversell guarantee;
> - idempotent orders over gRPC with service identity, and a payment saga with compensations;
> - payment on the provider's own page, with a signed webhook: Stripe in test mode, and a local stand-in so it all runs with no account and no key (phase 17, in progress);
> - live notifications over WebSocket, load-tested with k6;
> - referral codes with discounts: visits per link, orders priced with the code (free ones included), results per code (phase 15);
> - Terraform for GCP, tested on mock providers but not yet applied.
>
> 2026-12-23: phase 17, slice (c), with TicketStudio's F7: "refunded" means the provider gave the money back. A refund it holds stays `refunding` until its webhook or a check says otherwise, and one that fails, even after it succeeded, is in the admin's Problems at once, until a person makes it again at the provider. A cancelled event stops taking money: its open payment pages close, and refused cards are counted. `make e2e` passed in 132.6 s, with 100 orders paid on the page refunded 1.13 s after the cancel and an open page closed in 158 ms, and TicketStudio's e2e passed against this stack, 236 tests ([how a payment ends](docs/architecture.md#how-a-payment-on-the-providers-page-ends)). Next, slice (d): the first run against Stripe itself, in test mode, and its wiring for GCP.
>
> 2026-12-23: phase 17, slice (b): whatever the provider's webhook does, no buyer is charged without seats or a refund. Twenty copies pay once, a forged, altered or old one changes nothing, and one that never comes is found by asking the provider: through the whole stack that order was paid in 24.2 s (budget 30 s). When an order expires `payments` closes its page, and money that still lands is refunded, in 3.2 s. The webhook has its own rate limit, and every payment is counted by who found it, so a webhook that stops arriving shows. `make e2e` passed in 118.3 s ([how a payment ends](docs/architecture.md#how-a-payment-on-the-providers-page-ends)).
>
> 2026-12-23: phase 17, slice (a), with TicketStudio's F7: a buyer pays on the provider's page and comes back to an order that turns "Paid". `payments` opens the session, the order shows the link to its buyer alone, and only a webhook with a valid signature settles it. `psp-sandbox` answers Stripe's calls on a laptop and in CI, so the code that will talk to Stripe is the code under test ([ADR 0016](docs/adr/0016-one-provider-adapter-and-a-stand-in.md)). `make e2e` passed in 91.8 s, and TicketStudio's e2e passed against this stack, 232 tests: Pay → the payment page in 863 ms at p95 (target 2 s), approve → "Paid" on screen in 721 ms (target 1.5 s; [TicketStudio's verified facts](https://github.com/listerineh/ticketstudio/blob/main/docs/verified-facts.md)). Not run against Stripe yet: that is slice (d).
>
> 2026-12-23: phases 13 and 16 are done, with TicketStudio's F6, the admin console. The new `reporting` service counts what the platform sells from the messages of the other services, and no service waits for it ([ADR 0015](docs/adr/0015-reporting-service.md)). Admins read the revenue by day or business, and a business reads its event's sales per block. Admins also see what went wrong and send a dead letter again, once, with a reason; the audit log now has new businesses and retries too (C24, C26). `make e2e` passed in 87.7 s, with a sale in its business's numbers 768 ms later at p95 (target 5 s), and TicketStudio's e2e passed against this stack, 229 tests ([verified facts](docs/verified-facts.md)). Next in the roadmap: phase 17, a real payment gateway; phase 10, the first apply on GCP, is still open.
>
> 2026-12-22: phase 13, slice (c), with TicketStudio's F6: an admin cancels an event for good, with a reason (C23). `inventory` closes it, and `orders` refunds every paid order once, whatever the redeliveries; an order paid after the cancel is found on the worker's next pass, and each buyer hears why over the socket ([ADR 0007](docs/adr/0007-payment-saga-by-events.md)). `make e2e` passed in 72.4 s, with 100 paid orders refunded 728 ms after the cancel, and TicketStudio's e2e passed against this stack, 213 tests ([verified facts](docs/verified-facts.md)).
>
> 2026-12-22: phase 13, slice (b), with TicketStudio's F6: an admin finds any event (C21), takes a published one off sale with a reason (C22) and reads what admins did (C24). One transaction in `catalog` changes the event, writes the audit row and queues the message; `inventory` then refuses new holds, frees the open ones and keeps sold seats sold ([ADR 0014](docs/adr/0014-unpublish-and-the-audit-log.md)). Each order keeps a copy of its event, so a paid order still names an event with no public page. `make e2e` passed in 58.7 s, the held seat freed on the live map 6.6 ms after the answer, and TicketStudio's e2e passed against this stack, 205 tests ([verified facts](docs/verified-facts.md)).
>
> 2026-12-21: phase 13 started with TicketStudio's F6 slice (a), the admin console: identity lists every business for admins, newest first with its first member (C20). Both repos' e2e passed ([verified facts](docs/verified-facts.md)).
>
> 2026-12-21: TicketStudio's desktop pass is done; its slice (c) (the Studio's pages: the events, venues and referral codes as tables, an event's page and the codes beside a form) needed no change here either. The contract is unchanged, `make e2e` passed, and TicketStudio's e2e passed against this stack, 180 tests, with tap → hold at p95 36 ms and Pay → "Paid" at p95 812 ms ([TicketStudio's verified facts](https://github.com/listerineh/ticketstudio/blob/main/docs/verified-facts.md)).
>
> 2026-12-20: TicketStudio's desktop pass, slice (b) (the box office's pages laid out for desktop: the event page and the seat picker beside their facts, checkout and the order beside their total, My tickets as a table), needed no change here either: the contract is unchanged and TicketStudio's e2e passed against this stack, 180 tests, with tap → hold at p95 36 ms and Pay → "Paid" at p95 567 ms.
>
> 2026-12-18: TicketStudio's desktop pass, slice (a) (a page grid, the shell, the Studio as an app with a sidebar, motion), needed no change here: the HTTP contract is the same, byte for byte in both repos, and TicketStudio's e2e passed against this stack, 178 tests with every timing within budget ([TicketStudio's verified facts](https://github.com/listerineh/ticketstudio/blob/main/docs/verified-facts.md)).

> Done 2026-12-16: phase 15, referrals and discounts, with TicketStudio's F5. A new `promotions` service (Go on PostgreSQL, behind its own identity sidecar, [ADR 0013](docs/adr/0013-promotions-service.md)) keeps each business's referral codes (C16): unique across the platform, at most 100 per event, each with an optional fixed or percentage discount and a ticket cap. It learns each event's business, slug and currency from `catalog.event.published`, so it never calls catalog. A link opened (C17) is a public route that answers the code's event and counts one visit per code, visitor and UTC day; the visitor is a SHA-256 of TicketStudio's random visitor id, never an IP. `orders` prices an order with a code (C18): it asks `promotions` for the discount, refuses a total the buyer was not shown, reserves the tickets against the cap (given back when the order is cancelled or expires) and pays a free order with no payment. `promotions` counts each paid order with a code once, from `orders.order.paid`, and answers the results per code (C19): visits, paid orders, tickets and discount given, with a total. At the last slice `make e2e` passed in 55.6 s with the results checked through the gateway, and TicketStudio's e2e passed against this stack (168 passed; [verified facts](docs/verified-facts.md)).
>
> Done 2026-12-14: phase 14, discovery, with TicketStudio's F4. `GET /v1/events` lists one city's upcoming events by a normalized city key and leaves out events that started more than 3 hours ago, and `GET /v1/events/cities` counts the cities on sale, with the centre of their events' pins. A venue and an event's venue take optional `coordinates` (C15), set on a draft and locked once published, also stored as GeoJSON. `GET /v1/events/near` (C14) lists the published events within a radius of a point, nearest first with their distance in metres, from a `2dsphere` index with `$geoNear`. The public reads (C12–C14 and the public event) carry `Cache-Control: public, max-age=0, s-maxage=60, stale-while-revalidate=300` and an `ETag`, and answer `If-None-Match` with 304. `make load-discovery` reads them at 200 a second with a p95 under 6 ms, 4.6 ms for the near read. TicketStudio built the city lists, the venue pin, near me and sharing on them (each event's own preview image is drawn in TicketStudio's BFF from the public event), and its e2e passed against this stack at each slice ([verified-facts](docs/verified-facts.md)). Next: phase 15, referrals and discounts, with TicketStudio's F5.
>
> Done on 2026-12-11 (TicketStudio's Checkpoint F3): phase 12, venues and mixed inventory, built together with [TicketStudio](https://github.com/listerineh/ticketstudio). Its storefront half closed on 2026-12-09 with TicketStudio's Checkpoint F2; the venue library came with its studio (F3) and is in use since 2026-12-10, when TicketStudio's Studio began saving venues and their layouts here; since the same day its event wizard keeps drafts here, filled in step by step at the version each step read, and businesses publish them there: a published event keeps its layout, prices and limit, while its name, date and description stay editable. A scripted walkthrough, a new business publishing a two-block event and a buyer then paying for a seat, runs against this stack in TicketStudio's e2e. For TicketStudio's Checkpoint F3, a lost refresh answer no longer signs anyone out on any instance ([ADR 0011](docs/adr/0011-a-lost-refresh-answer.md)), and `make load-studio` measures 50 businesses renewing their session and reading their events (p95 under 20 ms, [verified-facts](docs/verified-facts.md)). Done so far: standing zones, purchase limits, orders from a hold, the buyer's order list, a public live channel per event that updates every open seat map, the [architecture in C4](docs/architecture.md), an HTTP contract both repos test against the same JSON Schemas, and [Grafana dashboards and Jaeger search](docs/observability.md) that work out of the box. Next on GCP: phase 10, the first apply. See the [roadmap](#roadmap).

## Architecture

```mermaid
flowchart LR
    client([Client])

    subgraph edge[Edge]
        gw[gateway<br/><sub>Go · rate limit · breakers · deadlines</sub>]
    end

    subgraph identity[Identity]
        auth[auth<br/><sub>Go</sub>]
        authdb[(Postgres)]
        auth --- authdb
    end

    subgraph catalogpod[catalog · shared network namespace]
        sc[sidecar<br/><sub>Go · :4000</sub>]
        cat[catalog<br/><sub>Node/TS · 127.0.0.1:3000</sub>]
        sc -->|loopback| cat
    end
    mongo[(MongoDB API<br/><sub>catalog: events + outbox<br/>notifier: notifications, tickets</sub>)]
    cat --- mongo

    subgraph orderspod[orders · shared network namespace]
        osc[sidecar<br/><sub>Go · :4000</sub>]
        ord[orders<br/><sub>Python · FastAPI · 127.0.0.1:8083</sub>]
        osc -->|loopback| ord
    end
    orddb[(Postgres<br/><sub>orders + outbox</sub>)]
    ord --- orddb

    nats{{NATS JetStream}}

    subgraph inventorypod[inventory · shared network namespace]
        isc[sidecar<br/><sub>Go · :4000 HTTP · :4001 h2c</sub>]
        inv[inventory<br/><sub>Go · 127.0.0.1:8082 · gRPC :9090</sub>]
        isc -->|loopback| inv
    end
    invdb[(Postgres<br/><sub>seats, holds, inbox</sub>)]
    inv --- invdb

    subgraph promopod[promotions · shared network namespace]
        psc[sidecar<br/><sub>Go · :4000</sub>]
        promo[promotions<br/><sub>Go · 127.0.0.1:8085</sub>]
        psc -->|loopback| promo
    end
    promodb[(Postgres<br/><sub>published events, referral codes,<br/>visits, redemptions, paid orders</sub>)]
    promo --- promodb

    subgraph reportpod[reporting · shared network namespace]
        rsc[sidecar<br/><sub>Go · :4000</sub>]
        rep[reporting<br/><sub>Go · 127.0.0.1:8086</sub>]
        rsc -->|loopback| rep
    end
    repdb[(Postgres<br/><sub>message log, events, blocks,<br/>orders, failed payments</sub>)]
    rep --- repdb

    subgraph paypod[payments · shared network namespace]
        paysc[sidecar<br/><sub>Go · :4000</sub>]
        pay[payments<br/><sub>Python · 127.0.0.1:8084 · events, webhook</sub>]
        paysc -->|loopback| pay
    end
    paydb[(Postgres<br/><sub>payments, inbox, outbox</sub>)]
    pay --- paydb
    psp[[test tokens<br/><sub>paymentToken, for the e2e and load tests</sub>]]
    pay -.- psp
    pspbox[psp-sandbox<br/><sub>Go · :8090 · stand-in for the provider</sub>]
    pay -->|sessions, refunds| pspbox
    pspbox -->|signed webhook| gw
    gw -->|/v1/payments/webhooks| paysc

    subgraph notifierpod[notifier · shared network namespace]
        nsc[sidecar<br/><sub>Go · :4000</sub>]
        notif[notifier<br/><sub>Node/TS · WebSocket · 127.0.0.1:3001</sub>]
        nsc -->|loopback| notif
    end
    notif --- mongo

    subgraph obs[Observability]
        otel[OTel Collector]
        jaeger[Jaeger]
        prom[Prometheus]
        graf[Grafana]
        otel --> jaeger & prom
        graf --> jaeger & prom
    end

    client -->|HTTPS| gw
    gw -->|/v1/events| sc
    gw -->|/v1/inventory| isc
    gw -->|/v1/business/events/*/referrals<br/>/v1/referrals| psc
    gw -->|/v1/business/events/*/sales<br/>/v1/admin/reports<br/>/v1/admin/audit/retries| rsc
    gw -->|/v1/orders| osc
    gw -->|/v1/notifications · WebSocket| nsc
    gw -->|/v1/auth, /.well-known| auth
    sc & isc & psc & rsc & osc & nsc & paysc -.->|JWKS, cached| auth
    ord -.->|client_credentials| auth

    ord ==>|gRPC over h2c · service token| isc
    ord ==>|/internal/referrals · service token| psc
    cat ==>|outbox relay| nats
    nats ==>|catalog.event.published| inv & promo & rep
    nats ==>|orders.order.paid · cancelled · expired| promo
    nats ==>|orders.order.paid · refunded<br/>orders.refund.requested<br/>payments.payment.failed · refunded<br/>refund_failed · attempt_refused| rep
    inv -.->|inventory.availability.changed · core NATS| nats
    nats -.->|inventory.availability.changed| notif
    ord ==>|outbox relay| nats
    nats ==>|orders.order.placed · expired<br/>orders.refund.requested| pay
    pay ==>|outbox relay| nats
    nats ==>|payments.payment.* · catalog.event.cancelled| ord
    nats ==>|orders.order.paid · cancelled · expired · refunded| notif

    gw & sc & cat & auth & inv & ord & pay & notif -.->|OTLP| otel
```

Thick arrows are the asynchronous flow. [docs/architecture.md](docs/architecture.md#architecture-in-c4) draws the system in C4: context, containers (with how each maps to GCP), the components of orders and the notifier, and a hold followed through to "Paid". It also explains each component, and the ADRs record why.

### A request, end to end

Creating an event is the most guarded path today. The gateway routes, the sidecar authorizes, and the service only ever sees a verified identity.

```mermaid
sequenceDiagram
    autonumber
    actor C as Client
    participant G as gateway
    participant A as auth
    participant S as catalog sidecar
    participant K as catalog
    participant M as MongoDB

    C->>G: POST /v1/auth/token {email, password}
    G->>A: forward
    A-->>C: 200 {access_token (RS256, 15 min)}

    C->>G: POST /v1/events + Bearer token
    Note over G: new trace (client traceparent kept as a link)<br/>strips X-User-*, sets X-Request-Id
    G->>S: forward with the gateway's traceparent
    Note over S: policy: POST /v1/events = role:business<br/>verify alg, kid, signature, then iss/aud/exp
    alt no token, forged, tampered or expired
        S-->>C: 401 + WWW-Authenticate
    else valid token, wrong role
        S-->>C: 403 insufficient_role
    else business member
        S->>K: X-User-Id, X-User-Roles, X-Business-Id (Authorization removed)
        K->>M: insert event (createdBy = token sub, owned by its business)
        K-->>C: 201 Created + Location, X-Trace-Id
    end
```

### Publishing an event: the first asynchronous flow

Publishing must change the event and announce it **without** a distributed transaction. The catalog writes the state change and the message in one MongoDB transaction (outbox). The relay delivers it at least once. The inventory makes the effect exactly-once with an inbox.

```mermaid
sequenceDiagram
    autonumber
    actor O as Organizer
    participant K as catalog
    participant M as MongoDB
    participant R as relay (in catalog)
    participant N as NATS JetStream
    participant I as inventory
    participant P as Postgres

    O->>K: POST /v1/events/{id}/publish (via gateway + sidecar)
    K->>M: transaction: status=published AND insert outbox row (+ traceparent)
    K-->>O: 200 published
    R->>M: lease pending rows (findOneAndUpdate, lockedUntil)
    R->>N: publish catalog.event.published, Nats-Msg-Id = event id
    Note over N: repeat publish within 2 min is dropped (dedup layer 1)
    N-->>R: PubAck
    R->>M: mark sent
    N->>I: deliver (at least once)
    I->>P: transaction: INSERT inbox ON CONFLICT DO NOTHING
    alt already in inbox (redelivery)
        I-->>N: ack, no effect (dedup layer 2)
    else new
        I->>P: insert every seat, commit
        I-->>N: ack
    end
    Note over I: contract violation → dlq.inventory.* (no retries)<br/>transient error → retry with backoff, DLQ after 5 attempts
```

### Holding seats without overselling

A buyer *holds* seats for 10 minutes while paying. One Postgres transaction makes the hold all-or-nothing. It locks the seats in a fixed order, so two buyers cannot deadlock, and takes them with one conditional `UPDATE` that only matches available seats or lapsed holds. A retry with the same `Idempotency-Key` returns the same hold. [ADR 0005](docs/adr/0005-seat-holds-in-postgres.md) explains why there is no Redis here yet.

```mermaid
stateDiagram-v2
    direction LR
    [*] --> available: event published
    available --> held: POST /v1/inventory/holds (all or nothing)
    held --> available: DELETE hold · TTL lapses (reclaimable at once, swept later)
    held --> sold: ConfirmHold after payment (only if the hold still owns every seat)
    sold --> [*]
```

### Placing an order: idempotent across a gRPC call

Orders and inventory cannot share a transaction, so every step is made safe to repeat. The inventory hold key is derived from the order, so any retry asks for the **same** hold. [ADR 0006](docs/adr/0006-orders-grpc-and-service-identity.md) covers the details.

```mermaid
sequenceDiagram
    autonumber
    actor B as Buyer
    participant O as orders (FastAPI)
    participant A as auth
    participant S as inventory sidecar (h2c)
    participant I as inventory (gRPC)
    participant N as NATS

    B->>O: POST /v1/orders + Idempotency-Key (via gateway + orders sidecar)
    O->>O: tx1: INSERT order(pending) ON CONFLICT (buyer, key) DO NOTHING
    O->>A: client_credentials (cached, one refresh per burst)
    O->>S: HoldSeats(idempotency_key = order-<id>), deadline 2 s
    Note over S: role:service, else grpc-status 16 / 7
    S->>I: x-user-id = svc:orders
    alt seats taken
        I-->>O: FAILED_PRECONDITION + PreconditionFailure
        O-->>B: 409 order rejected, unavailableSeats
    else held
        I-->>O: Hold (seats, prices, total)
        O->>O: tx2: UPDATE … WHERE status='pending' + outbox row
        O-->>B: 201 awaiting_payment (a retry gets 200, same order)
        O-)N: relay publishes orders.order.placed
    end
```

### Paying a hold the buyer already has (phase 12, C5)

A storefront lets the buyer hold seats first, with a countdown, and pay afterwards. Then the order must not hold again (the buyer's own hold would block it): `POST /v1/orders` takes `{holdId, paymentToken}` instead of `{eventId, seatIds}`. Orders reads the hold over gRPC and writes the order already awaiting payment, in one transaction with its outbox row. A partial unique index allows one open order per hold, so twenty cards tapped at once make one order. A declined card cancels the order but leaves the hold to the buyer, who can try another card before it lapses.

```mermaid
sequenceDiagram
    autonumber
    actor B as Buyer
    participant O as orders
    participant I as inventory (gRPC)
    participant N as NATS

    B->>O: POST /v1/orders {holdId, paymentToken} + Idempotency-Key
    O->>I: GetHold(holdId, buyer)
    alt someone else's or unknown
        O-->>B: 404 hold_not_found
    else lapsed, released or paid
        O-->>B: 409 hold_expired / hold_not_active
    else held
        O->>O: one tx: INSERT order(awaiting_payment, from_hold) + outbox row
        alt another order is already paying it
            O-->>B: 409 order_in_progress (unique index)
        else
            O-->>B: 201 awaiting_payment
            O-)N: orders.order.placed → the saga below
        end
    end
```

### Paying: a saga on events, with compensations

Nothing after the order is synchronous. Orders, payments and inventory each own their state, and they agree through events plus one gRPC call. An order for a hold can ask for the provider's page (`checkout`, C27): `payments` opens a session there, the order shows its buyer alone the link, and the provider's signed webhook settles the payment. When the order expires, `payments` closes that page; a buyer who paid just before is refunded. If a webhook never comes, `payments` finds the payment by asking the provider. A test token instead is answered at once, only where `PAYMENTS_ALLOW_TOKENS` is on (Compose and CI): `tok_ok` approves, `tok_declined` declines, `tok_flaky` fails twice and then approves. Every consumer has an inbox, an outbox, retries with backoff and a dead-letter subject. [ADR 0007](docs/adr/0007-payment-saga-by-events.md) records the design and what it costs.

```mermaid
sequenceDiagram
    autonumber
    participant O as orders
    participant N as NATS
    participant P as payments
    participant X as provider
    participant I as inventory (gRPC)

    O-)N: orders.order.placed (outbox)
    N->>P: deliver (durable payments-charges)
    alt the provider's page (checkout, C27)
        P->>P: write the payment as pending
        P->>X: open a session, idempotency key = payment id
        P-)N: payments.payment.action_required → orders keeps the link
        Note over X: the buyer pays there, or leaves and comes back
        X->>P: signed webhook (C28), sent again until it is taken
        P->>P: check the signature, then one tx: inbox + pending → succeeded + outbox
        P-)N: payments.payment.succeeded
    else a test token
        P->>X: charge, idempotency key = order id (outside the transaction)
        Note over P,X: tok_flaky times out twice: nak, redelivered after 1 s, then 5 s
        P->>P: one tx: inbox + payment (UNIQUE order_id) + outbox
        P-)N: payments.payment.succeeded / failed
    end
    N->>O: deliver (durable orders-payments)
    Note over O: one tx holding the order row lock (SELECT … FOR UPDATE)
    alt succeeded
        O->>I: ConfirmHold
        alt seats still ours
            I-->>O: ok → paid
        else hold lapsed
            I-->>O: FAILED_PRECONDITION, GetHold says expired
            O-)N: orders.refund.requested → refunding
            N->>P: refund (idempotent by payment id)
            P-)N: payments.payment.refunded → orders: refunded
        end
    else failed
        O->>I: ReleaseHold → cancelled, seats free again<br/>(an order from the buyer's own hold keeps it)
    end
    Note over O,N: Later, an admin cancels the event (C23): catalog.event.cancelled
    loop each paid order, in batches
        O-)N: orders.refund.requested → refunding (a free order: refunded at once)
        N->>P: refund (idempotent by payment id)
        P-)N: payments.payment.refunded → orders: refunded
    end
```

```mermaid
stateDiagram-v2
    direction LR
    [*] --> pending: POST /v1/orders
    pending --> rejected: seats taken
    pending --> awaiting_payment: seats held
    awaiting_payment --> paid: payment succeeded + ConfirmHold
    [*] --> awaiting_payment: POST /v1/orders with holdId (C5)
    awaiting_payment --> cancelled: payment failed + ReleaseHold (kept if from the buyer's hold)
    awaiting_payment --> expired: hold lapsed (sweeper, SKIP LOCKED) or event cancelled
    awaiting_payment --> refunding: payment succeeded, hold already lost
    expired --> refunding: late payment succeeded
    paid --> refunding: event cancelled (C23)
    paid --> refunded: event cancelled, free order
    refunding --> refunded: payments.payment.refunded
    paid --> [*]
    cancelled --> [*]
    refunded --> [*]
    rejected --> [*]
```

### Businesses and sessions that renew (phase 11)

An admin creates a business and its first member in one call (`POST /v1/admin/businesses`), and lists every business, newest first and a page at a time, each with its first member (`GET /v1/admin/businesses`, C20). `GET /v1/admin/audit/businesses` says which admin created each one (C24). The member's token carries `business` and a `business_id` claim; the sidecar forwards it as `X-Business-Id`, and catalog lets only that business's members publish its events. A member lists its business's events, drafts included and newest first, with `GET /v1/business/events`; public reads (`GET /v1/events…`) show published events only, so a draft is a 404 until it is published. A draft may start with its details only: the member reads it with `GET /v1/business/events/{id}` and fills it in with `PATCH /v1/events/{id}`, a merge patch carrying the `version` it read (stale is 409 `version_conflict`). Once published, only the name, date and description still change; a patch of the venue, layout or limit is 409 `event_not_draft`, because the inventory was made from them; publishing answers 422 `event_incomplete`, naming the venue, layout, prices or limit still missing. A business also keeps a venue library (`/v1/business/venues`): venues with saved layouts, blocks without prices, each save carrying the version it read, so a stale one is 409; another business's venue is 404. Access tokens still last 15 minutes. Logging in also returns a refresh token, which auth turns into a new pair once and only once:

```mermaid
sequenceDiagram
    autonumber
    participant B as BFF or client
    participant A as auth
    B->>A: POST /v1/auth/refresh (token r1)
    A-->>B: new access token + r2 (r1 spent)
    B->>A: r1 again, within 5 s (a racing request)
    A-->>B: the same r2, not a third token
    B->>A: r1 again, later
    A-->>B: 401 invalid_refresh, and the whole family is revoked
```

Only SHA-256 hashes of refresh tokens are stored, and the successor is derived from the spent token, so a repeat inside the grace window gets the same answer. Later, a spent token gets that answer again while its successor has never been used (the client lost the answer on the way); once the successor is used, it revokes the family. [ADR 0010](docs/adr/0010-business-accounts-and-refresh-tokens.md) and [ADR 0011](docs/adr/0011-a-lost-refresh-answer.md) have the trade-offs.

### Telling the buyer: notifications over a WebSocket

Every final order state is an event. The notifier stores it once (the notification's `_id` is the event id) and fans it out on core NATS, so whichever replica holds the buyer's socket pushes it. Browsers cannot send `Authorization` on a WebSocket upgrade, so an authenticated request first trades the token for a **single-use, 30-second ticket**, and the JWT never appears in a URL. [ADR 0008](docs/adr/0008-notifier-and-gateway-resilience.md) has the details.

```mermaid
sequenceDiagram
    autonumber
    actor B as Buyer
    participant G as gateway
    participant S as notifier sidecar
    participant N as notifier
    participant M as MongoDB
    participant Q as NATS

    B->>G: POST /v1/notifications/ws-ticket + Bearer token
    G->>S: forward
    Note over S: role:buyer, JWT verified
    S->>N: X-User-Id
    N->>M: store sha256(ticket), expires in 30 s
    N-->>B: 201 {ticket}
    B->>G: GET /v1/notifications/ws?ticket=… (Upgrade: websocket)
    G->>S: forward (no deadline for upgrades)
    Note over S: public route: the ticket is the credential
    S->>N: upgrade request
    N->>M: findOneAndDelete(ticket, not expired)
    alt missing, expired or already used
        N-->>B: 401, no upgrade
    else valid
        N-->>B: 101 Switching Protocols, then {"type":"ready"}
    end
    Q->>N: orders.order.paid (durable consumer, inbox = _id)
    N->>M: insert notification once
    N-)Q: notifier.live.<buyer> (core NATS fan-out)
    Q-)N: every replica hears it
    N-->>B: {"type":"notification","notification":{"kind":"paid",…}}
```

**Live seat map.** An event's page also opens `GET /v1/notifications/events/{eventId}/ws`, with no token and no ticket: the channel is public and read-only. Inventory numbers each committed change to an event's seats and zones (`seq`) and publishes it after commit; the notifier sends it to every page on that event. A page reads `GET /v1/inventory/events/{id}/availability`, which answers the `seq` its state includes, then applies changes numbered right after it; a gap means a lost message, and the page reads the availability again. The gateway names the client in `X-Client-Ip` (a client's own is dropped), and the notifier allows 4 channels per client and event and 10,000 per instance, refusing more with 429 before the upgrade.

### Holding up in a flash sale

The gateway refuses what it cannot serve before it costs anything downstream. Then it stops sending traffic to a failing service and gives every request a deadline that the rest of the path honours.

```mermaid
flowchart LR
    req([request]) --> rl{rate limit<br/><sub>token bucket per IP<br/>writes strict, reads lenient,<br/>referral visits and<br/>payment webhooks their own</sub>}
    rl -->|over budget| r429[429 + Retry-After]
    rl -->|ok| dl[deadline<br/><sub>X-Request-Deadline = now + 10 s</sub>]
    dl --> cb{circuit breaker<br/><sub>per upstream</sub>}
    cb -->|open| r503[503 at once + Retry-After]
    cb -->|closed or probe| sc[sidecar<br/><sub>504 if the deadline passed</sub>]
    sc --> svc[service<br/><sub>orders: gRPC timeout = min 2 s, remaining</sub>]
```

```mermaid
stateDiagram-v2
    direction LR
    [*] --> closed
    closed --> open: ≥ 50% of ≥ 20 calls failed in 10 s (5xx, timeout, connection)
    open --> half_open: after 5 s
    half_open --> closed: the one probe succeeds
    half_open --> open: the probe fails
```

**Measured with k6** (`make load`, one laptop, rate limit off, everything else as deployed):

| Scenario | Result |
|---|---|
| Flash sale: 500 buyers at once on 100 seats | exactly 100 holds, 400 conflicts, nothing else |
| 200 holds/s for 60 s | hold p99 **3.59 ms**, 0 errors |
| Ramp to 600 holds/s | sustained, 0 failed requests out of 109,497 |

The busiest container at ~400 holds/s was the sidecar checking JWTs (26% CPU), not Postgres (21%). So, per [ADR 0005](docs/adr/0005-seat-holds-in-postgres.md), **there is no Redis** in front of the holds.

### On GCP: scale to zero, about $0.12 a month

[`infra/terraform`](infra/terraform/) describes the same system on GCP, sized for free tiers ([ADR 0009](docs/adr/0009-gcp-cloud-run-and-pubsub.md)). It is written and tested on mock providers in CI; it has not been applied yet.

```mermaid
flowchart LR
    user([buyer]) -->|HTTPS| gw[gateway<br/><sub>Cloud Run, the only public service</sub>]
    subgraph run[Cloud Run · internal ingress · scale to zero]
        auth[auth]
        cat[catalog + sidecar]
        inv[inventory + sidecar<br/><sub>HTTP + gRPC on one h2c port</sub>]
        ord[orders + sidecar]
        pay[payments + sidecar]
        notif[notifier + sidecar<br/><sub>one instance</sub>]
    end
    gw --> auth & cat & inv & ord & notif
    ord -->|gRPC, TLS| inv
    ord -->|HTTP| cat
    subgraph vpc[VPC · Direct VPC egress, no NAT]
        vm[(Postgres on the free e2-micro<br/><sub>no public IP</sub>)]
    end
    auth & inv & ord & pay -->|5432| vm
    cat & notif -->|MONGODB-OIDC| fs[(Firestore Enterprise<br/><sub>MongoDB compatibility</sub>)]
    cat & ord & pay -.->|publish| ps{{Pub/Sub<br/><sub>catalog · orders · payments</sub>}}
    ps -.->|push, OIDC| inv & ord & pay & notif
    sch[Cloud Scheduler<br/><sub>3 free jobs</sub>] -.->|POST /internal/tick| ord & cat & pay
    vm -->|nightly pg_dumpall| gcs[(Cloud Storage)]
```

Locally the transport is NATS; on GCP each service runs with `*_BUS=pubsub`. Nothing runs between requests: Pub/Sub pushes each event, the outbox is drained before the response, and Cloud Scheduler calls the periodic work.

```mermaid
sequenceDiagram
    participant ps as Pub/Sub
    participant sc as sidecar
    participant svc as service
    ps->>sc: POST /internal/pubsub/{subscription}<br/>OIDC token of the invoker account
    sc->>sc: Google signature, audience = this service, email allowed?
    sc->>svc: forward (X-User-Id google:{email})
    svc->>svc: inbox + effect in one transaction
    alt processed, or a duplicate
        svc-->>ps: 204
    else transient failure
        svc-->>ps: 503 → retried with 1–30 s backoff
    else poison
        svc-->>ps: 422 → after 5 attempts, dead-letter topic
    end
```

| Piece | Free tier it fits in | Expected |
|---|---|---|
| Cloud Run, 7 services (1 vCPU per instance, app + sidecar) | 180k vCPU-s, 360k GiB-s, 2M requests a month | $0 |
| Postgres on an `e2-micro`, 20 GB standard disk | 1 VM, 30 GB-month | $0 |
| Pub/Sub · Cloud Scheduler (3 jobs) · Cloud Storage | 10 GiB a month · 3 jobs · 5 GB-month | $0 |
| Firestore Enterprise | 1 GiB, 50k reads, 40k writes a day | ≈ $0 (TTL deletes: cents) |
| Secret Manager, 8 versions | 6 versions | ≈ $0.12 |

Terraform validations refuse a paid region, a disk over the free 30 GB and a fourth Scheduler job. No password is ever in state: secrets are written with `secret_data_wo` from ephemeral values.

## What is in it

| Component | Language | Store | Responsibilities | Status |
|---|---|---|---|---|
| [`gateway`](gateway/) | Go (stdlib) | none | Prefix routing (a `*` segment matches any one path segment), request IDs, body limits, readiness that aggregates upstreams, graceful drain; rate limit per IP, a circuit breaker per upstream, request deadlines. It is a public trace root. | done |
| [`identity`](identity/) · auth | Go | Postgres | Registration, argon2id passwords, RS256 tokens, JWKS, OIDC discovery, key rotation. Roles `buyer`, `business`, `admin`; businesses created by an admin, with an audit row of who did; rotating refresh tokens with reuse detection (phase 11) | done |
| [`identity`](identity/) · sidecar | Go | JWKS cache | Default-deny route policy, token and role checks, trusted identity headers (the caller's business included) | done |
| [`catalog`](catalog/) | Node 22 · TypeScript · Fastify | MongoDB API | Events and seat-map layouts, each business's venue library, keyset pagination. Publish writes to a transactional outbox, and a relay sends it to NATS. | done |
| [`inventory`](inventory/) | Go | Postgres | Materialises seats from `catalog.event.published` (inbox, DLQ). Availability API. Seat holds: atomic, idempotent, TTL, swept. gRPC `Hold/Confirm/Release/Get` for services. | done |
| [`promotions`](promotions/) | Go | Postgres | A business's referral codes on its published events (C16): unique across the platform, a fixed or percentage discount, an optional cap. A link opened (C17, public) answers the code's event and counts one visit per visitor and day. Learns each event's business and slug from `catalog.event.published`. A redemption reserves an order's tickets against the cap, all or nothing, and an order cancelled or expired gives them back (C18). Counts each paid order with a code once and answers the results per code, at most 100 codes an event (C19). | done |
| [`reporting`](reporting/) | Go | Postgres | What the platform sells, counted from the messages of catalog, orders and payments ([ADR 0015](docs/adr/0015-reporting-service.md)). Keeps its own log of them, without the buyer's id, counts each once whatever order they arrive in, and can count the whole log again (`reporting rebuild`). It only listens: no service waits for it. Admins read the revenue by day or business, and a business its event's sales per block. It also lists what went wrong in any service (payments refused, refunds not finished, dead letters), and an admin can send a dead letter again, once, with a reason the audit log keeps. | done |
| [`orders`](orders/) | Python 3.12 · FastAPI · SQLAlchemy 2 | Postgres | Idempotent order placement (`Idempotency-Key`) over gRPC seat holds, service token, outbox → NATS. The payment saga: confirm, release, refund, expiry. Orders from the buyer's own hold (C5, phase 12). The buyer's orders, newest first, by an opaque keyset cursor (`GET /v1/orders`, C6). An order priced with a referral code: a quote, a frozen price, free orders paid with no payment (C18, phase 15, in progress). When an event is cancelled, every paid order of it refunded once, and the counts for admins (C23, phase 13). | done |
| [`payments`](payments/) | Python 3.12 · FastAPI · SQLAlchemy 2 | Postgres | Charges and refunds from order events, idempotent by order and payment id. Two adapters behind a port ([ADR 0016](docs/adr/0016-one-provider-adapter-and-a-stand-in.md)): Stripe's hosted page in test mode, with a signed webhook, and test tokens for the e2e and load tests. | done |
| [`psp-sandbox`](psp-sandbox/) | Go (stdlib) | none | Local and CI only, never deployed: stands in for the payment provider ([ADR 0016](docs/adr/0016-one-provider-adapter-and-a-stand-in.md)). The Stripe calls `payments` makes, a payment page at `localhost:8090`, signed webhooks with retries. | done |
| [`notifier`](notifier/) | Node 22 · TypeScript · Fastify | MongoDB API | Order outcomes to the buyer over WebSocket (single-use ticket), history API, fan-out across replicas on core NATS. | done |
| [`infra/terraform`](infra/terraform/) | Terraform | GCS state | GCP: network, Postgres VM, seven Cloud Run services with sidecars, Pub/Sub routing, Scheduler, Firestore, secrets. `terraform test` on mock providers. | written, not applied |

## Engineering practices

- **Zero trust between services.**
  - Every service binds to loopback behind an auth sidecar.
  - Identity headers are set only by the sidecar, and only after it verifies the token.
  - See [ADR 0004](docs/adr/0004-auth-tokens-and-sidecar.md).
- **Security tested against known attacks:**
  - `alg=none`;
  - HS256/RS256 algorithm confusion;
  - a payload tampered after signing;
  - a foreign key claiming our `kid`;
  - spoofed `X-User-*` headers;
  - user enumeration through login timing.
- **No overselling, proven by tests.**
  - 200 concurrent buyers on one seat → exactly 1 hold.
  - 50 buyers on overlapping seat sets → no seat in two holds and no deadlock, checked by an invariant query.
  - 20 real buyers through the gateway → one 201, nineteen 409s.
- **Idempotency end to end, across services.**
  - 50 concurrent identical checkouts → one order and one event (integration).
  - 20 through the whole stack → one order and one held seat (e2e).
  - A crash or outage between the database and the gRPC call resumes the same order with the same hold.
- **A saga with compensations, not a distributed transaction.**
  - Payments charges outside its transaction and records the result with an inbox, so 50 concurrent deliveries make one payment.
  - Orders applies each payment event in one transaction holding the order row lock, so 20 concurrent deliveries confirm once, and the expiry sweeper (`SKIP LOCKED`) never races a payment.
  - Money taken for lost seats, or for an event cancelled later, is refunded through `orders.refund.requested`.
  - A buyer pays on the provider's page: the webhook is believed only after its signature and age check out, and 20 at once make one payment ([ADR 0016](docs/adr/0016-one-provider-adapter-and-a-stand-in.md)).
  - E2E covers the provider's page, approved, declined, no token and a flaky provider ([ADR 0007](docs/adr/0007-payment-saga-by-events.md)).
- **Holding up under load.**
  - Per-IP rate limit (separate budgets for writes, reads, referral visits, which all come from TicketStudio's BFF, and the payment provider's webhooks), a circuit breaker per upstream that stops calling a failing service, and a deadline that the sidecar and orders honour.
  - k6 on the hold path: 500 buyers on 100 seats → exactly 100 holds; 200 holds/s at p99 3.59 ms; 600 holds/s sustained ([ADR 0008](docs/adr/0008-notifier-and-gateway-resilience.md), [ADR 0005](docs/adr/0005-seat-holds-in-postgres.md)).
- **At-least-once delivery, exactly-once effects.**
  - Transactional outbox in the producer.
  - Two dedup layers: JetStream `Nats-Msg-Id`, and a consumer inbox written in the same transaction as the effect.
  - Poison messages are dead-lettered.
  - Tested by delivering one message twice, and ten times concurrently ([ADR 0002](docs/adr/0002-message-broker-nats-jetstream.md)).
- **Contracts between services.** [`contracts/`](contracts/) holds versioned JSON Schemas. The producer validates what it emits, and the consumer validates the shared example and its own fixtures.
- **Contracts with the frontend.** [`contracts/http/`](contracts/http/) holds what TicketStudio reads, exported from its zod schemas. Each service validates its answers against these files, the e2e validates every real answer through the gateway, and CI refuses a v1 edit that is not backward compatible.
- **Observability from day one.**
  - OpenTelemetry traces and RED metrics in every service; logs carry `trace_id`.
  - The e2e suite asserts that one trace spans gateway → sidecar → catalog → MongoDB, and that one checkout trace crosses orders → inventory gRPC → NATS → payments → NATS → orders.
- **Tests at every level, against real dependencies.** CI runs real Postgres and MongoDB and **fails if an integration or e2e test is skipped**. E2E drives the whole Compose stack through the gateway only.
- **Operability.**
  - Configuration is 12-factor env, validated at startup with every error reported.
  - `/healthz` and `/readyz` are separate endpoints.
  - On SIGTERM, readiness fails first, then the service waits a drain delay, then in-flight requests finish.
- **Containers** ([ADR 0012](docs/adr/0012-container-images-smaller-faster-hardened.md), numbers in [verified-facts](docs/verified-facts.md)):
  - multi-stage builds, base images pinned by digest; Go and Node on distroless Debian 13, Python on a slim image patched at build time (pip removed), its compiled extensions stripped and its layers flattened;
  - every service runs non-root with a read-only root filesystem, no Linux capabilities and `no-new-privileges`;
  - the seven images are 7.9% smaller unpacked than before ADR 0012 (Python −17% to −19%); a one-line change rebuilds in under 5 s;
  - CI keeps a per-service layer cache: build plus start 80 s warm, against 169 s before.
- **Supply chain:**
  - `govulncheck`, `npm audit` and `pip-audit` (on a hashed lock export) run in CI;
  - Trivy scans every image (ten with psp-sandbox) and their Dockerfiles in CI and fails on any fixable HIGH or CRITICAL; a CycloneDX SBOM per image is kept as an artifact;
  - Dependabot proposes base-image, Compose and CI-action patches weekly, after a 14-day cooldown;
  - lockfiles are verified;
  - signing keys live in volumes or Secret Manager, never in the repo.
- **Cost as a requirement:** local runs use only open-source software, and the GCP deployment fits free tiers, about $0.12 a month ([ADR 0001](docs/adr/0001-document-store-mongodb-api-on-firestore.md), [ADR 0003](docs/adr/0003-observability-backends-at-zero-cost.md), [ADR 0009](docs/adr/0009-gcp-cloud-run-and-pubsub.md)).
- **Infrastructure as code, checked like code.** CI runs `terraform fmt`, `validate`, tflint, trivy (0 findings; every ignore states its cost reason) and `terraform test` on mock providers. Passwords and keys never reach Terraform state.
- **Conventional Commits**, enforced by commitlint locally and in CI.
- **Only measured numbers.** [docs/verified-facts.md](docs/verified-facts.md) records each result with the command that produced it and its conditions.

## Quick start

Requires Docker, Go 1.27.5 or later and Node 22.

```bash
git clone https://github.com/listerineh/ticketmesh && cd ticketmesh
git config core.hooksPath .githooks   # commit-message linting
make up                               # whole stack, healthy
make e2e                              # e2e suite through the gateway
```

Try it:

```bash
# A public read
curl -s localhost:8080/v1/events | jq

# Log in as the local organizer, a member of a sample business (test credentials seeded by compose)
TOKEN=$(curl -s localhost:8080/v1/auth/token \
  -d '{"email":"organizer@ticketmesh.test","password":"local-organizer-pass"}' | jq -r .access_token)

# Create an event; the response carries X-Trace-Id
curl -si localhost:8080/v1/events -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' -d '{
  "slug":"demo-night","name":"Demo Night","venue":{"name":"Teatro Sucre","city":"Quito"},
  "startsAt":"2027-06-01T20:00:00-05:00","currency":"USD",
  "seatMap":{"sections":[{"id":"platea","name":"Platea","priceCents":5000,"rows":[{"label":"A","seats":20}]}]}}'
```

Create a business as the local admin; its member then logs in with role `business` and a `business_id` claim:

```bash
ADMIN=$(curl -s localhost:8080/v1/auth/token \
  -d '{"email":"admin@ticketmesh.test","password":"local-admin-password"}' | jq -r .access_token)
curl -s localhost:8080/v1/admin/businesses -H "Authorization: Bearer $ADMIN" -d '{
  "name":"Demo productions","member":{"email":"owner@ticketmesh.test","password":"a-long-member-password"}}' | jq
```

Then open the trace in **Jaeger** at <http://localhost:16686>. **Prometheus** is at <http://localhost:9090> and **Grafana** at <http://localhost:3000>, with two dashboards under *ticketmesh*: *Services* (rate, errors and latency per service and route, recent traces) and *Saga and events* (each consumer's ack, retry and poison). All UIs are bound to `127.0.0.1`. [docs/observability.md](docs/observability.md) explains how to read them, and gives PromQL to paste and how to go from a request's `X-Trace-Id` to its trace.

### Make targets

| Target | What it does |
|---|---|
| `make up` / `make down` | Start the stack and wait for healthy / stop it and remove its volumes |
| `make e2e` | Start the stack and run the e2e suite through the gateway |
| `make test` | Unit tests for every service |
| `make test-identity-it` | Identity integration tests on a throwaway Postgres |
| `make test-inventory-it` | Inventory integration tests on a throwaway Postgres and NATS JetStream |
| `make test-promotions-it` | Promotions integration tests on a throwaway Postgres |
| `make test-reporting-it` | Reporting integration tests on a throwaway Postgres and NATS JetStream |
| `make test-orders-it` | Orders tests (unit, integration, saga, gRPC wire) on a throwaway Postgres |
| `make test-payments-it` | Payments tests (unit, contract, integration) on a throwaway Postgres |
| `make test-psp-sandbox` | The payment provider's stand-in: unit tests with `-race` |
| `make test-notifier-it` | Notifier tests (unit, contract, real WebSockets, MongoDB) on a throwaway MongoDB |
| `make load` | k6 load test of the seat-hold path; results in `load/results/` |
| `make load-orders` | k6 load test of the buyer's order list (`GET /v1/orders`, first page); results in `load/results/` |
| `make load-studio` | k6 load test of the Studio's reads: 50 businesses renew their session and read their first page of events for 60 s; results in `load/results/` |
| `make load-discovery` | k6 load test of the storefront's discovery reads: 300 events in 10 cities, then 200 public reads a second for 60 s (events by city, every city's events, the cities on sale, events near a point); results in `load/results/` |
| `make load-live` | k6 load test of an event's live channel: 500 anonymous sockets while a buyer holds and releases 10 times a second; results in `load/results/` |
| `make gen-python` | Regenerate the Python gRPC stubs (Go: `buf generate`) |
| `make test-catalog-it` | Catalog integration tests on a throwaway MongoDB |
| `make rotate-keys` | Add a new signing key; tokens signed with the old key stay valid |
| `make logs` | Follow the application logs |
| `make image-report` | Build times (cold, warm, one-line changes) and each image's shipped and unpacked size |
| `make scan-images` | Trivy on the Dockerfiles and on the images `make up` built (fixable HIGH and CRITICAL fail); SBOMs in `sbom/` |
| `make tf-init` / `make tf-check` | Install Terraform providers / fmt, validate, tflint, trivy and `terraform test` on mocks (no GCP access) |

## Repository layout

```
gateway/      Go edge proxy
identity/     Go auth service + sidecar (one module, two binaries)
catalog/      Node/TS events service + outbox relay
inventory/    Go seat inventory: NATS consumer with inbox, holds over HTTP and gRPC
promotions/   Go referral codes, visits, redemptions and results (C16–C19): NATS consumer of published events and orders
reporting/    Go sales and problems for admins and businesses: a log of messages and the numbers counted from it
orders/       Python orders service (FastAPI, uv): idempotent placement, payment saga, outbox
payments/     Python payments service (uv): provider port (Stripe in test mode, test tokens), signed webhook, inbox, outbox
psp-sandbox/  Go stand-in for the payment provider (Stripe's calls, page and webhooks), local and CI only
notifier/     Node/TS notifications: JetStream consumer, WebSocket with single-use tickets
load/         k6 load test of the hold path and its Compose override
contracts/    versioned event schemas, and the HTTP contract TicketStudio reads
e2e/          Go e2e suite, talks only to the gateway
observability/  collector, Prometheus, Grafana data sources and dashboards
infra/terraform/  GCP: bootstrap (state bucket), prod, modules network · data · service · messaging
docs/         spec, architecture, plan, ADRs, verified facts
```

## Roadmap

| Phase | Slice | Status |
|---|---|---|
| 0 | Foundations: spec, architecture, plan, Conventional Commits | ✅ |
| 1 | Gateway + catalog on MongoDB, Compose, CI | ✅ |
| 2 | Observability: OpenTelemetry, Jaeger, Prometheus, Grafana | ✅ |
| 3 | Auth service + sidecar: RS256 JWT, JWKS, key rotation | ✅ |
| 4 | NATS JetStream, catalog outbox, idempotent inventory consumer | ✅ |
| 5 | Seat holds in Postgres, oversell proof | ✅ |
| 6 | Orders (FastAPI) with idempotency keys, gRPC holds, service tokens | ✅ |
| 7 | Payments + saga with compensations | ✅ |
| 8 | Notifier (WebSocket), rate limiting, circuit breaker, deadlines, load tests | ✅ |
| 9 | GCP in Terraform: Cloud Run to zero, Pub/Sub push, Postgres on the free VM, Firestore; `terraform test` in CI | ✅ written and tested on mocks |
| 10 | First apply: image build in CI (Workload Identity Federation), `plan` in CI, a Pub/Sub emulator e2e, telemetry on GCP | 🚧 next |
| 11 | Accounts and roles: buyer, business, admin; business accounts created by an admin; refresh tokens; email verification later | ✅ ADR 0010, businesses and the admin endpoint, refresh tokens, events owned by businesses; email verification after v1 |
| 12 | Venues and mixed inventory: a reusable venue library, seated blocks and standing zones, purchase limits chosen per event (up to N per order, or one per account; enforced at the hold), live seat changes | ✅ done (TicketStudio's Checkpoint F3, 2026-12-11): layout v2, event by slug, seat availability, the buyer's active holds, orders from a hold, standing places in holds and orders, purchase limits at the hold, the buyer's order list, live seat changes on a public channel per event, each business's venue library with versioned saves, event drafts filled in step by step (`PATCH` at a version, publish refuses an incomplete one with 422), a published event's name, date and description editable at its version |
| 13 | Event lifecycle and admin controls: unpublish to draft, cancel with refunds, audit log | ✅ done (TicketStudio's F6, 2026-12-23): slice (a), every business for admins (C20), done 2026-12-21; slice (b), unpublish to draft and the audit log (C21, C22, C24, [ADR 0014](docs/adr/0014-unpublish-and-the-audit-log.md)), done 2026-12-22, with each order keeping a snapshot of its event; slice (c), cancel with refunds (C23, C25), done 2026-12-22: an admin cancels an event for good, `inventory` closes it, and `orders` refunds every paid order with the admin's reason; an audit row for each new business came with phase 16 |
| 14 | Discovery: by city and by distance, public event data cached at the edge | ✅ done (TicketStudio's F4, 2026-12-14): lists by city and the cities on sale, a pin on venues and events (C15), near a point (C14), edge cache headers with ETag on the public reads; p95 under 6 ms at 200 reads/s |
| 15 | Referrals and discounts, fixed or percentage, free tickets included (new `promotions` service) | ✅ done (TicketStudio's F5, 2026-12-16): codes per event (C16), the link's visits (C17), the discount priced by `orders` with free orders (C18), results per code (C19); [ADR 0013](docs/adr/0013-promotions-service.md) |
| 16 | Reporting: sales, occupancy, referrals, platform revenue (new `reporting` service) | ✅ done (TicketStudio's F6, 2026-12-23): a service that keeps the messages and counts them ([ADR 0015](docs/adr/0015-reporting-service.md)) answers sales, revenue and problems, with the retry of a dead letter; TicketStudio has their pages |
| 17 | A real payment gateway (hosted checkout, signed webhooks, 3-D Secure) behind a provider port | 🚧 in progress with TicketStudio's F7: Stripe in test mode; an order can be paid on the provider's page through the local stand-in ([ADR 0016](docs/adr/0016-one-provider-adapter-and-a-stand-in.md)); slice (a), pay there and come back, done 2026-12-23 with TicketStudio's checkout; slice (b), webhooks that repeat, lie or never come, and slice (c), refunds that wait or fail and refused cards, done the same day; the run against Stripe and the GCP wiring are next |
| 18 | Data model and analytics: data contracts, a dimensional model, DuckDB / BigQuery, PII rules | 🗓 planned |
| 19 | Tickets and transfer: a paid order issues tickets owned by an account; a buyer gives a ticket to another account | 🗓 planned |

Full plan: [docs/plan.md](docs/plan.md).

## Documentation

- [Spec](docs/spec.md): goals, flows, non-functional requirements
- [Architecture](docs/architecture.md): C4 views, services, data, communication, testing strategy
- [Plan](docs/plan.md): phases as vertical slices
- [Decisions (ADRs)](docs/adr/):
  - [0001](docs/adr/0001-document-store-mongodb-api-on-firestore.md) MongoDB API on Firestore, chosen on cost;
  - [0002](docs/adr/0002-message-broker-nats-jetstream.md) NATS JetStream locally (on GCP superseded by 0009);
  - [0003](docs/adr/0003-observability-backends-at-zero-cost.md) observability at zero cost;
  - [0004](docs/adr/0004-auth-tokens-and-sidecar.md) access tokens and the sidecar;
  - [0005](docs/adr/0005-seat-holds-in-postgres.md) seat holds in Postgres; the load test kept Redis out;
  - [0006](docs/adr/0006-orders-grpc-and-service-identity.md) orders: idempotency across gRPC, service identity, gRPC through the sidecar;
  - [0007](docs/adr/0007-payment-saga-by-events.md) the payment saga on events, compensations, and the duplicated-Python debt;
  - [0008](docs/adr/0008-notifier-and-gateway-resilience.md) notifications over WebSocket with single-use tickets, and the gateway's rate limit, breakers and deadlines;
  - [0009](docs/adr/0009-gcp-cloud-run-and-pubsub.md) GCP: Cloud Run that scales to zero, Pub/Sub push instead of NATS, the cost table and the known gaps;
  - [0010](docs/adr/0010-business-accounts-and-refresh-tokens.md) business accounts and roles, one member per business in v1, rotating refresh tokens with reuse detection.
  - [0011](docs/adr/0011-a-lost-refresh-answer.md) a spent refresh token whose successor is unused is a lost answer, not a theft;
  - [0012](docs/adr/0012-container-images-smaller-faster-hardened.md) container images: smaller, faster to build, hardened;
  - [0013](docs/adr/0013-promotions-service.md) referral codes and discounts in their own service;
  - [0014](docs/adr/0014-unpublish-and-the-audit-log.md) unpublishing an event, and the audit log in the same transaction;
  - [0015](docs/adr/0015-reporting-service.md) reports counted from a log of messages, in a service nobody waits for;
  - [0016](docs/adr/0016-one-provider-adapter-and-a-stand-in.md) one adapter for the payment provider, and a local stand-in for its server.
- [Verified facts](docs/verified-facts.md): measured results only

## License

[MIT](LICENSE)
