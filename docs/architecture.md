# ticketmesh — architecture

## Architecture in C4

The views follow the [C4 model](https://c4model.com/): system context (level 1), containers (level 2), components of the two services with the most moving parts (level 3), and one dynamic view. The frontend draws its own side in [TicketStudio's architecture](https://github.com/listerineh/ticketstudio/blob/main/docs/architecture.md).

Each view is also exported to [`docs/c4/`](c4/) as SVG and PNG, beside its Mermaid source (`.mmd`), for slides and documents:

| View | Source | SVG | PNG |
|---|---|---|---|
| Level 1: system context | [mmd](c4/01-context.mmd) | [svg](c4/01-context.svg) | [png](c4/01-context.png) |
| Level 2: calls and data | [mmd](c4/02-containers-calls-and-data.mmd) | [svg](c4/02-containers-calls-and-data.svg) | [png](c4/02-containers-calls-and-data.png) |
| Level 2: events | [mmd](c4/03-containers-events.mmd) | [svg](c4/03-containers-events.svg) | [png](c4/03-containers-events.png) |
| Level 3: orders | [mmd](c4/04-orders-components.mmd) | [svg](c4/04-orders-components.svg) | [png](c4/04-orders-components.png) |
| Level 3: notifier | [mmd](c4/05-notifier-components.mmd) | [svg](c4/05-notifier-components.svg) | [png](c4/05-notifier-components.png) |
| Dynamic: hold → paid | [mmd](c4/06-hold-to-paid.mmd) | [svg](c4/06-hold-to-paid.svg) | [png](c4/06-hold-to-paid.png) |

The `.mmd` sources match this file as of 2026-12-23 (phase 17 b1: `payments` hears an expired order, in `03-containers-events`; before that the same day, checkpoint (a): the provider's page in `01-context` and `06-hold-to-paid`, which still paid with a sample card; the SVG and PNG exports of both are older; before that the same day, a4: payments has a sidecar, and the lines to `psp-sandbox` are built, in `02-containers-calls-and-data`; before that 2026-12-22, phase 16 d4: `reporting` reads every dead letter and sends one again, in both container views; before that the same day, d3: the gateway reaches `reporting`, in `02-containers-calls-and-data`; before that the same day, d2: `reporting` in both container views, and catalog's three messages in `03-containers-events`, which still showed one; before that the same day, phase 13 c4: orders hears a cancelled event and refunds its paid orders, in `03-containers-events` and `04-orders-components`; before that 2026-12-21, b5a: orders reads the event an order names from catalog, in `02-containers-calls-and-data` and `04-orders-components`; before that 2026-12-16, phase 15 c3: orders prices an order with a referral code; checkpoint (d): `promotions` drawn in both container views, which it had been missing since slice a). The orders components view (`04-orders-components`) and both container views (`02`, `03`) changed then and wait for the owner to export them again. The calls-and-data view (`02-containers-calls-and-data`) was rendered again with Mermaid 11 on 2026-12-14 (owner); the other exports date from 2026-12-11 or 2026-12-09. The diagrams in this file are the source of truth, so an edit to one must also update its `.mmd` and be exported again (for example with `npx @mermaid-js/mermaid-cli -i docs/c4/<view>.mmd -o docs/c4/<view>.svg`, and `-s 3` for the PNG).

In every view, a solid arrow is a call the caller waits for, and a dotted arrow is asynchronous or in the background: an event, a token fetch, a JWKS refresh. Each arrow names its protocol.

### Level 1: system context

```mermaid
C4Context
  title ticketmesh: system context

  Person(buyer, "Buyer", "Browses events, holds seats and standing places, pays, follows the order")
  Person(organizer, "Business member", "Creates venues and events for their business, publishes them")
  Person(admin, "Admin", "Creates business accounts (phase 11); unpublishes and cancels events (phase 13)")
  System_Ext(studio, "TicketStudio", "SvelteKit storefront and studio; its server is the BFF that holds the session")
  System(tm, "ticketmesh", "Catalog, seat and zone inventory, orders, the payment saga, notifications")
  System_Ext(psp, "Payment provider", "Its own page takes the payment: Stripe in test mode, with psp-sandbox standing in for it locally and in CI (ADR 0016)")
  Person(operator, "Operator", "Runs the stack, reads traces and metrics, plans Terraform")

  Rel(buyer, studio, "Uses", "HTTPS")
  Rel(organizer, studio, "Uses", "HTTPS")
  Rel(admin, studio, "Uses the admin console", "HTTPS")
  Rel(studio, tm, "Calls the API with the user's token", "HTTPS, JSON")
  Rel(buyer, tm, "Order status, an event's live seat map", "WebSocket")
  Rel(buyer, psp, "Pays on its page", "HTTPS")
  Rel(tm, psp, "Opens payment sessions, refunds", "HTTPS")
  Rel(psp, tm, "Says what was paid", "signed webhook")
  Rel(operator, tm, "Runs and observes", "Compose, Grafana, Jaeger")

  UpdateLayoutConfig($c4ShapeInRow="3", $c4BoundaryInRow="1")
```

### Level 2: containers (local, `docker-compose.yml`)

Every container in `docker-compose.yml` appears once. `payments` calls `psp-sandbox` for an order that asks for the hosted page (phase 17); the browser goes there itself, and its webhook comes back through the gateway. Every service except the gateway, auth and psp-sandbox sits behind its own **auth sidecar**:
- the service listens on `127.0.0.1` only, inside the sidecar's network namespace;
- the sidecar is the only thing that can reach it, and the only thing that turns a credential into an identity (ADR 0004).

**Calls and data.** Who calls whom, and where each service keeps its state.

```mermaid
flowchart TB
    studio["<b>TicketStudio BFF</b><br/><sub>[Software system]</sub>"]
    browser(["<b>Browser</b><br/><sub>[Person: buyer]</sub>"])

    subgraph tm["ticketmesh [Software system]"]
        gw["<b>gateway</b><br/><sub>[Container: Go]<br/>routing, rate limit, breakers,<br/>deadlines, X-Client-Ip</sub>"]
        subgraph pc["catalog pod"]
            catsc["<b>catalog-sidecar</b><br/><sub>[Container: Go]</sub>"] --> cat["<b>catalog</b><br/><sub>[Container: Node, Fastify]<br/>venues, events, layouts,<br/>drafts, a business's events,<br/>lists by city, cities on sale</sub>"]
        end
        subgraph pi["inventory pod"]
            invsc["<b>inventory-sidecar</b><br/><sub>[Container: Go]<br/>HTTP :4000, gRPC :4001</sub>"] --> inv["<b>inventory</b><br/><sub>[Container: Go]<br/>seats, zones, holds</sub>"]
        end
        subgraph po["orders pod"]
            ordsc["<b>orders-sidecar</b><br/><sub>[Container: Go]</sub>"] --> ord["<b>orders</b><br/><sub>[Container: Python, FastAPI]<br/>orders, the saga</sub>"]
        end
        subgraph pn["notifier pod"]
            notsc["<b>notifier-sidecar</b><br/><sub>[Container: Go]</sub>"] --> notif["<b>notifier</b><br/><sub>[Container: Node, Fastify]<br/>notifications, sockets</sub>"]
        end
        subgraph pp["promotions pod"]
            promosc["<b>promotions-sidecar</b><br/><sub>[Container: Go]</sub>"] --> promo["<b>promotions</b><br/><sub>[Container: Go]<br/>referral codes, visits,<br/>redemptions, results per code</sub>"]
        end
        subgraph pr["reporting pod"]
            repsc["<b>reporting-sidecar</b><br/><sub>[Container: Go]</sub>"] --> rep["<b>reporting</b><br/><sub>[Container: Go]<br/>a log of messages, the sales<br/>counted from it, dead letters</sub>"]
        end
        auth["<b>auth</b><br/><sub>[Container: Go]<br/>users, businesses, RS256 tokens,<br/>refresh tokens, JWKS</sub>"]
        keygen["<b>auth-keygen</b><br/><sub>[Container: Go, one-shot]<br/>first signing key</sub>"]
        paysc["<b>payments-sidecar</b><br/><sub>[Container: Go]</sub>"] --> pay["<b>payments</b><br/><sub>[Container: Python]<br/>charges, refunds;<br/>events, the provider's webhook</sub>"]
        psp["<b>psp-sandbox</b><br/><sub>[Container: Go, local and CI only]<br/>stands in for the payment provider:<br/>its page, signed webhooks</sub>"]
        authdb[("<b>auth-db</b><br/><sub>[Postgres]</sub>")]
        invdb[("<b>inventory-db</b><br/><sub>[Postgres]</sub>")]
        orddb[("<b>orders-db</b><br/><sub>[Postgres]</sub>")]
        paydb[("<b>payments-db</b><br/><sub>[Postgres]</sub>")]
        promodb[("<b>promotions-db</b><br/><sub>[Postgres]</sub>")]
        repdb[("<b>reporting-db</b><br/><sub>[Postgres]</sub>")]
        mongo[("<b>mongo</b><br/><sub>[MongoDB 8]</sub>")]
        subgraph obs["telemetry"]
            otel["<b>otel-collector</b><br/><sub>[Container]</sub>"] --> jaeger["<b>jaeger</b><br/><sub>[traces]</sub>"]
            otel --> prom["<b>prometheus</b><br/><sub>[metrics]</sub>"]
            grafana["<b>grafana</b><br/><sub>[dashboards]</sub>"] --> prom & jaeger
        end
    end

    studio -->|HTTPS, JSON, bearer token| gw
    browser -->|WebSocket| gw
    gw -->|HTTP| auth
    gw -->|HTTP, WebSocket| catsc & invsc & ordsc & notsc & promosc & repsc & paysc
    ord -->|gRPC h2c, service token| invsc
    ord -->|HTTP, service token:<br/>quote, redeem, release| promosc
    ord -->|HTTP, public read:<br/>the event an order names| catsc
    ord -.->|HTTP, client_credentials| auth
    keygen -.->|key volume| auth
    auth -->|SQL| authdb
    inv -->|SQL| invdb
    ord -->|SQL| orddb
    pay -->|SQL| paydb
    browser -->|payment page| psp
    pay -->|sessions, refunds| psp
    psp -->|signed webhook| gw
    promo -->|SQL| promodb
    rep -->|SQL| repdb
    cat & notif -->|MongoDB wire| mongo
```

Not drawn, to keep the view readable: every sidecar fetches auth's JWKS over HTTP and caches it, and every service exports traces and metrics to `otel-collector` over OTLP.

**Events.** Each arrow names its NATS subject. "outbox" means written in the same transaction as the change and relayed to JetStream; "core" means plain NATS, fire and forget. Not drawn: the notifier's own fan-out between its replicas, on core `notifier.live.<buyer>` (see its level 3 view).

```mermaid
flowchart LR
    cat["<b>catalog</b>"]
    inv["<b>inventory</b>"]
    ord["<b>orders</b>"]
    pay["<b>payments</b>"]
    notif["<b>notifier</b>"]
    promo["<b>promotions</b>"]
    rep["<b>reporting</b>"]
    nats{{"<b>nats</b><br/><sub>[Container: NATS JetStream]<br/>streams CATALOG, ORDERS,<br/>PAYMENTS, DLQ</sub>"}}

    cat -.->|outbox: catalog.event.published,<br/>catalog.event.unpublished,<br/>catalog.event.cancelled| nats
    ord -.->|outbox: orders.order.*,<br/>orders.refund.requested| nats
    pay -.->|outbox: payments.payment.*| nats
    inv -.->|core: inventory.availability.changed| nats
    nats -.->|catalog.event.published| inv & promo & rep
    nats -.->|catalog.event.unpublished,<br/>catalog.event.cancelled| inv
    nats -.->|payments.payment.*,<br/>catalog.event.cancelled| ord
    nats -.->|orders.order.placed, expired,<br/>orders.refund.requested| pay
    nats -.->|orders.order.paid, cancelled,<br/>expired, refunded;<br/>core: inventory.availability.changed| notif
    nats -.->|orders.order.paid, cancelled,<br/>expired| promo
    nats -.->|orders.order.paid, refunded,<br/>orders.refund.requested,<br/>payments.payment.failed, refunded,<br/>refund_failed, attempt_refused,<br/>every dead letter| rep
    rep -.->|a dead letter, retried<br/>by an admin| nats
```

**On GCP** (`infra/terraform/`, [ADR 0009](adr/0009-gcp-cloud-run-and-pubsub.md)) the same containers are deployed as follows. Nothing is applied yet (phase 10).

| Local container | On GCP |
|---|---|
| `gateway` | Cloud Run service `gateway`, the only public one |
| `auth`, `auth-keygen` | Cloud Run service `auth`; the signing key is a Secret Manager secret mounted as a file, so there is no keygen job |
| `catalog` + `catalog-sidecar`, `inventory` + `inventory-sidecar`, `orders` + `orders-sidecar`, `notifier` + `notifier-sidecar` | one Cloud Run service each, with the sidecar as the ingress container and the app on loopback |
| `payments` | Cloud Run service `payments`, with a sidecar: Pub/Sub push and Scheduler ticks reach `/internal/*` through it |
| `psp-sandbox` | never deployed: the real provider takes its place (ADR 0016) |
| `auth-db`, `inventory-db`, `orders-db`, `payments-db` | one Postgres container on the free `e2-micro` VM, a database and role per service |
| `mongo` | Firestore Enterprise with MongoDB compatibility, one database |
| `nats` | Pub/Sub: one topic per stream plus `inventory`, one push subscription per consumer, a dead-letter topic; Cloud Scheduler ticks drain the outboxes |
| `otel-collector`, `jaeger`, `prometheus`, `grafana` | not deployed; telemetry is off on GCP until ADR 0003 is decided for it |

### Level 3: orders

```mermaid
flowchart LR
    sc["<b>orders-sidecar</b><br/><sub>[Container]</sub>"]
    subgraph orders["orders [Container: Python 3.12, FastAPI]"]
        api["<b>api</b><br/><sub>[Component]<br/>POST and GET /v1/orders,<br/>GET /v1/orders/{id},<br/>POST /v1/orders/quote,<br/>GET /v1/admin/events/{id}/refunds;<br/>trusts X-User-Id</sub>"]
        service["<b>service</b><br/><sub>[Component]<br/>placement: claim the Idempotency-Key,<br/>hold over gRPC, write order and outbox;<br/>price with a referral code, free orders</sub>"]
        promoc["<b>promotions client</b><br/><sub>[Component]<br/>quote, redeem, release;<br/>one call with a deadline</sub>"]
        saga["<b>saga</b><br/><sub>[Component]<br/>paid, cancelled, refunding, refunded;<br/>the expiry sweeper</sub>"]
        refunds["<b>refunds</b><br/><sub>[Component]<br/>cancelled events; a worker refunds<br/>their paid orders in batches<br/>and expires the waiting ones</sub>"]
        invc["<b>inventory client</b><br/><sub>[Component]<br/>Hold, Confirm, Release, Get;<br/>deadline-sized timeouts</sub>"]
        tokens["<b>tokens</b><br/><sub>[Component]<br/>client_credentials, refreshed early</sub>"]
        consumer["<b>consumer</b><br/><sub>[Component]<br/>JetStream payments.payment.*,<br/>catalog.event.cancelled;<br/>inbox, DLQ</sub>"]
        push["<b>pubsub</b><br/><sub>[Component]<br/>GCP: /internal/pubsub/*, /internal/tick</sub>"]
        outbox["<b>outbox relay</b><br/><sub>[Component]<br/>rows to JetStream, Nats-Msg-Id</sub>"]
        models["<b>models</b><br/><sub>[Component]<br/>SQLAlchemy 2; schema by Alembic</sub>"]
    end
    invsc["<b>inventory-sidecar</b><br/><sub>[Container]</sub>"]
    promosc["<b>promotions-sidecar</b><br/><sub>[Container]</sub>"]
    auth["<b>auth</b><br/><sub>[Container]</sub>"]
    db[("<b>orders-db</b><br/><sub>[Postgres]</sub>")]
    nats{{"<b>nats</b><br/><sub>[Container]</sub>"}}

    sc -->|HTTP| api
    sc -->|HTTP, google rule| push
    api --> service
    service --> invc
    saga --> invc
    invc -->|gRPC h2c| invsc
    invc --> tokens
    service --> promoc
    promoc -->|HTTP /internal/referrals| promosc
    promoc --> tokens
    tokens -.->|HTTP| auth
    consumer --> saga & refunds
    push --> saga & refunds
    nats -.->|payments.payment.*,<br/>catalog.event.cancelled| consumer
    service & saga & refunds --> models
    models -->|SQL| db
    outbox -->|SQL: unpublished rows| db
    outbox -.->|orders.order.*, orders.refund.requested| nats
```

`service` cannot put the database and the gRPC hold in one transaction, so it splits the work: claim the `(buyer, Idempotency-Key)` row, hold with the key `order-<id>`, then write the order and its outbox row (ADR 0006). The saga's states are drawn under [The payment saga](#the-payment-saga-choreography-adr-0007).

### Level 3: notifier

```mermaid
flowchart LR
    sc["<b>notifier-sidecar</b><br/><sub>[Container]</sub>"]
    subgraph notifier["notifier [Container: Node 22, Fastify]"]
        app["<b>app</b><br/><sub>[Component]<br/>POST /v1/notifications/ws-ticket,<br/>GET /v1/notifications, GET …/ws,<br/>GET …/events/{eventId}/ws</sub>"]
        store["<b>store</b><br/><sub>[Component]<br/>notifications once per event id;<br/>single-use tickets</sub>"]
        hub["<b>hub</b><br/><sub>[Component]<br/>buyer sockets on this instance</sub>"]
        ehub["<b>event hub</b><br/><sub>[Component]<br/>event sockets on this instance;<br/>4 per address and event, 10,000 in all</sub>"]
        consumer["<b>consumer</b><br/><sub>[Component]<br/>JetStream orders.order.paid, cancelled,<br/>expired, refunded; inbox, DLQ</sub>"]
        server["<b>server</b><br/><sub>[Component]<br/>core NATS subscriptions,<br/>drain on SIGTERM</sub>"]
        push["<b>pubsub</b><br/><sub>[Component]<br/>GCP: /internal/pubsub/*</sub>"]
        events["<b>events</b><br/><sub>[Component]<br/>zod readers of the contracts</sub>"]
    end
    gw["<b>gateway</b><br/><sub>[Container]</sub>"]
    mongo[("<b>mongo</b><br/><sub>[MongoDB API]</sub>")]
    nats{{"<b>nats</b><br/><sub>[Container]</sub>"}}

    gw -->|HTTP, WebSocket, X-Client-Ip| sc
    sc -->|HTTP, WebSocket| app
    sc -->|HTTP, google rule| push
    app --> store
    app --> hub & ehub
    store -->|MongoDB wire| mongo
    nats -.->|orders.order.*| consumer
    consumer --> events
    consumer --> store
    consumer -.->|core: notifier.live.buyer| nats
    nats -.->|core: notifier.live.*,<br/>inventory.availability.changed| server
    server --> hub & ehub
    push --> events
    push --> store & hub & ehub
```

Locally the consumer records a notification once, then publishes it on core NATS so that every replica pushes it to the sockets it holds. On GCP the notifier runs as one instance, and Pub/Sub push hands each message straight to its hubs.

### Dynamic view: hold → order → payment → paid

A buyer on TicketStudio holds two seats, pays on the provider's page and comes back to an order that turns "Paid" without a reload (C4, C27, C28 and the order socket). The provider's answer and the buyer's return race each other; only the signed webhook moves the money's state. The steps are numbered as in a C4 dynamic diagram.

```mermaid
sequenceDiagram
    autonumber
    actor B as Buyer's browser
    participant S as TicketStudio BFF
    participant G as gateway
    participant I as inventory<br/>(via its sidecar)
    participant O as orders<br/>(via its sidecar)
    participant N as nats
    participant P as payments<br/>(via its sidecar)
    participant X as payment provider<br/>(psp-sandbox locally)
    participant W as notifier<br/>(via its sidecar)

    B->>S: Hold 2 (form action)
    S->>G: POST /v1/inventory/holds, HTTPS
    G->>I: HTTP, buyer token checked by the sidecar
    I-->>N: core: inventory.availability.changed
    I->>G: 201 hold, expiresAt
    G->>S: 201
    B->>S: Pay (form action)
    S->>G: POST /v1/orders {holdId, checkout}, Idempotency-Key
    G->>O: HTTP
    O->>I: gRPC GetHold, service token
    O-->>N: outbox: orders.order.placed
    O->>S: 201 awaiting_payment
    N-->>P: orders.order.placed
    P->>X: open a session, idempotency key = payment id
    X->>P: its page's link
    P-->>N: outbox: payments.payment.action_required
    N-->>O: payments.payment.action_required
    S->>G: GET /v1/orders/{id}, until it has the link (3 s at most)
    G->>S: payment.url, for its buyer alone
    S->>B: 303 to the provider's page
    B->>X: approve
    X->>B: 303 to the order page (a hint, never a proof)
    X-->>G: signed webhook, sent again until it is taken
    G->>P: POST /v1/payments/webhooks/stripe
    B->>S: POST /orders/ws-ticket
    S->>G: POST /v1/notifications/ws-ticket
    G->>W: HTTP
    W->>B: single-use ticket, through the BFF
    B->>G: GET /v1/notifications/ws?ticket=…, WebSocket
    G->>W: upgrade, ticket redeemed once
    P-->>N: outbox: payments.payment.succeeded
    N-->>O: payments.payment.succeeded
    O->>I: gRPC ConfirmHold
    I-->>N: core: inventory.availability.changed
    O-->>N: outbox: orders.order.paid
    N-->>W: orders.order.paid
    W->>B: {type: paid}, WebSocket
```

## Services

| Service | Language | Store | Responsibility |
|---|---|---|---|
| `gateway` | Go (`net/http`, `httputil.ReverseProxy`) | none (rate-limit buckets and breakers in memory, ADR 0008) | Single entry point. It does no authorization. Route table from config, request ID, body limits, per-IP rate limit (strict writes, lenient reads, and separate budgets for referral visits and the payment provider's webhooks), per-upstream circuit breaker, request deadline (`X-Request-Deadline`), WebSocket pass-through, aggregated readiness |
| `auth` | Go | Postgres | Users and roles, businesses and their members (ADR 0010), login, RS256 access tokens, `POST /v1/admin/businesses` and `GET /v1/admin/businesses` (C8 and C20, with `ids=` for the businesses of one page of events; it checks the admin's token itself), an audit row of who created each business, in the same transaction (`GET /v1/admin/audit/businesses`, C24; businesses made before 2026-12-22 have none), the account's `email` in its access tokens (since F6 slice b, for the audit log's actor), rotating refresh tokens with reuse detection (`POST /v1/auth/refresh`; a spent token whose successor is still unused gets that successor again, ADR 0011), `client_credentials` service tokens (ADR 0006), `/.well-known/openid-configuration`, `/.well-known/jwks.json`, key rotation by adding a `.pem` |
| `sidecar` | Go (same module as auth, `identity/`) | none (JWKS cache) | Runs next to each service. Default-deny route policy, token checks, trusted identity headers, deadline check, HTTP and gRPC (see [The sidecar](#the-sidecar)) |
| `catalog` | Node 22 + TypeScript (Fastify) | MongoDB API | Venues, events, seat maps (document-shaped, variable layout). Publish writes `catalog.event.published` to an outbox. Admins read every event in any status, by date, latest first, with its business (`GET /v1/admin/events` and `/{id}`, C21; index `business_startsAt`). An admin takes a published event off sale (`POST /v1/admin/events/{id}/unpublish`, C22): it goes back to draft, and the audit row (collection `audit`, append-only, the admin named by `X-User-Id` and `X-User-Email`) and `catalog.event.unpublished` are written in the same transaction. An admin cancels an event for good the same way (`POST /v1/admin/events/{id}/cancel`, C23): `cancelled` with the time and the reason, which buyers read, and `catalog.event.cancelled`; from published or from an unpublished draft, and a second call answers the same event and writes nothing. `GET /v1/admin/audit` (C24) reads the log newest first. Public lists show published events only, from 3 hours before now (C12); a cancelled event's own page still answers, with its `cancellation`; `GET /v1/events?city=` lists one city by its stored key (accents removed, lower case, spaces collapsed; index `status_city_startsAt`) and `GET /v1/events/cities` counts the cities on sale (C13), each centred on the mean of its events' pins when any has one. An event's venue may carry its pin (`venue.coordinates`, C15), set on a draft and locked once published; catalog also stores it as GeoJSON (`location`, never shown) for the `location_2dsphere` index, which `GET /v1/events/near` (C14) reads with `$geoNear` (published events with a pin within a radius, nearest first, with their distance in metres, pages of 20 by offset over the 100 nearest); a 200 on any public read carries `Cache-Control: public, max-age=0, s-maxage=60, stale-while-revalidate=300` and an `ETag`, and `If-None-Match` gets 304 (B14); `GET /v1/business/events` lists the caller's business's events in every status, newest first (C11). A draft may be partial (details first); `PATCH /v1/events/{id}` fills it in at the `version` it was read at, and publish refuses (422 `event_incomplete`) until the venue, layout, prices and limit are there. A published event still takes a patch of its name, date and description; anything else is 409 `event_not_draft` |
| `inventory` | Go | Postgres (seats and holds; no Redis, ADR 0005) | Materialises seats from `catalog.event.published`. On `catalog.event.unpublished` or `catalog.event.cancelled` it closes the event (new holds are 404, as for an unknown event), then releases its active holds in a second transaction, recorded in the inbox; a hold that started before the close is refused when it commits (it re-reads the event row under lock), so none outlives the close. Sold seats stay sold; a later publish of an unpublished event reopens the same seats and adds only new ones. The catalog time on each message orders a publish and an unpublish of one event, so a stale one changes nothing. Seat state machine `available → held → sold`: atomic, idempotent holds with a TTL, swept. Buyer HTTP API, plus gRPC `Hold/Confirm/Release/Get` for services |
| `promotions` | Go | Postgres (published events with their business, slug and currency; referral codes, visits, redemptions and paid orders with a code) | A business's referral codes on its published events (C16, [ADR 0013](adr/0013-promotions-service.md)), unique across the platform. Learns each event's business and slug from `catalog.event.published` (a tolerant reader of `eventId`, `businessId` and `slug`), so a write never calls catalog. Reached at `/v1/business/events/*/referrals`: the gateway's one wildcard route, taking those paths from catalog's `/v1/business`; and at `/v1/referrals/{code}/visits` (C17), public in its sidecar, with its own gateway rate-limit bucket because every visit comes from TicketStudio's BFF. Visits are kept per code, visitor hash and UTC day, never an IP. From slice c it also answers `orders` on two internal routes, which the gateway does not route and its sidecar opens to service tokens only: what a code gives an order (`/internal/referrals/{code}/quote`) and the order's redemption (`…/redemptions`), which reserves its tickets against the code's cap, once per order and under a row lock; a second durable on `ORDERS` gives them back when the order is cancelled or expires. From slice d that durable also reads `orders.order.paid`: an order with a code is counted once (its tickets and discount, keyed by order id), and `GET /v1/business/events/{id}/referrals/results` (C19) answers every code of the event with its visits, paid orders, tickets and discount, and a total row, never cached. An event holds at most 100 codes: the 101st create is 409 `too_many_codes`, counted under the event's row lock. |
| `reporting` | Go | Postgres (a log of the messages it reads, without the buyer's id; events, blocks, orders and failed payments counted from it) | What the platform sells and what went wrong (phase 16, [ADR 0015](adr/0015-reporting-service.md)). It only listens: `catalog.event.published`, `orders.order.paid` and `refunded`, `orders.refund.requested`, `payments.payment.failed`, `refunded`, `refund_failed` and `attempt_refused`, from each stream's start. Each message is logged and counted once in one transaction, whatever the order they arrive in, and `reporting rebuild` counts the log again. Its reads (C26): `GET /v1/admin/reports/revenue`, by day or by business, for admins, and `GET /v1/business/events/{id}/sales`, per block, for the event's own business (404 for any other). Each is read in one snapshot, in Ecuador's days. It also reads the whole `DLQ` stream (`reporting-dead-letters`): `GET /v1/admin/reports/problems` lists the refunds not finished after 10 minutes, those that failed (at once, until one is made) and the dead letters, with the payments and cards refused in the last 7 days; `POST /v1/admin/reports/problems/{id}/retry` sends a dead letter to its own subject again, once, with an audit row (`GET /v1/admin/audit/retries`, C24) |
| `orders` | Python 3.12, FastAPI, SQLAlchemy 2, Alembic | Postgres | Orders with `Idempotency-Key`, holding seats over gRPC with a service token. Owns the order state machine of the payment saga (choreography, ADR 0007): confirm, release, refund request, expiry. From phase 13 (b5a) each order keeps a snapshot of its event (name, date, venue, city) in a JSONB column, read at placement from catalog's public `GET /v1/events/{id}` with a 1 s deadline, so an order still names an event that was unpublished later; a slow or failing catalog leaves the snapshot null and never blocks a sale. An order for a hold may ask for the provider's page with a `checkout` instead of a `paymentToken` (phase 17, C27): `payments` answers with the link, which the order keeps (`payment_url`) and shows to its buyer alone, only while it waits for payment and its hold lasts. The list says `payable` and never carries the link, a link that comes after the order ended is dropped, and a second attempt on the hold gets the waiting order's id. A total of 1 to 49 cents is refused, as the provider cannot charge it. When an admin cancels an event, a worker refunds its paid orders and an admin can count them (C23, c4). |
| `payments` | Python 3.12, FastAPI (health and the provider's webhook, on loopback) | Postgres | Charges on `orders.order.placed`, refunds on `orders.refund.requested`, for a lapsed hold or a cancelled event. Two ways to pay (phase 17, [ADR 0016](adr/0016-one-provider-adapter-and-a-stand-in.md)): a `checkout` in the message writes the payment as `pending`, opens a session at the provider with the payment's id as the idempotency key, and emits `payments.payment.action_required` with the link; the signed webhook (`POST /v1/payments/webhooks/stripe`, C28) then moves it to `succeeded` once. On `orders.order.expired` it closes the session, and the provider's answer decides: closed unpaid (or a session the provider does not know, which is also logged as an error), the payment ends as `expired` and nothing is emitted; paid first, it is settled as a webhook would and the saga refunds it. A check finds lost webhooks (`checker.py`): a payment `pending` for over 60 s is asked about every 30 s, the least recently asked first, at most 10 requests a second and 20 s a pass, and each is claimed in its row so replicas never share one. On GCP the 5-minute tick runs the pass instead of a loop. Every settled payment says who found it (`webhook`, `check` or `close`), in the log and in `payments_settled_total`. Money for an `expired` payment still moves it to `succeeded`, so it can be refunded. A refund is written as `refunding` first and followed by its answer, its webhooks (`refund.created`, `refund.updated`, `refund.failed`) or the check (after 60 s, then hourly): `payments.payment.refunded` goes out only when the provider says `succeeded`, and again if that refund fails and a person makes another. A refund that fails is `payments.payment.refund_failed`, and each card refused on the page (`payment_intent.payment_failed`) is `payments.payment.attempt_refused`; both are for `reporting`, and `orders` lets them pass. A session's id stays out of logs and errors, as it leads to the page. A `paymentToken` is charged at once by the simulated provider, only where `PAYMENTS_ALLOW_TOKENS` is on. A live key stops the service at start. Idempotent per `order_id` and per payment |
| `psp-sandbox` | Go (stdlib) | none (memory) | Local and CI only ([ADR 0016](adr/0016-one-provider-adapter-and-a-stand-in.md)). Stands in for the payment provider: the Stripe calls `payments` makes (create, read and expire a Checkout Session, refund, read a refund or list the last), a payment page in English and Spanish on `localhost:8090`, and signed webhooks sent again until taken. A test can ask it to lose a webhook, or to make a refund wait or fail |
| `notifier` | Node 22 + TypeScript (Fastify) | MongoDB API | Consumes `orders.order.{paid,cancelled,expired,refunded}` and stores each notification once (its `_id` is the event id); a refund's says why, with the admin's reason when the event was cancelled (C25). Fans out on core NATS to every replica and pushes over WebSocket after a single-use ticket handshake (ADR 0008). Also sends inventory's availability changes to each event's public channel (C3) |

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
| `role:buyer`, `role:business` | a user token with that role | holds, orders, WebSocket tickets / creating, editing (`PATCH /v1/events`), publishing and listing (`GET /v1/business/events`) events and keeping venues (`GET`, `POST`, `PUT /v1/business/venues`), which catalog then checks belong to the caller's business (`X-Business-Id`, ADR 0010); an event's sales (`GET /v1/business/events/*/sales`), which reporting checks the same way |
| `role:admin` | a user token with role admin | catalog's admin routes (`GET /v1/admin` for C21 and C24, `POST /v1/admin` for C22), which catalog checks again by `X-User-Roles`; orders' refund counts (C23), checked the same way; reporting's revenue, problems and retries (`GET` and `POST /v1/admin/reports`, C26; `GET /v1/admin/audit/retries`, C24), checked the same way; the gateway sends `/v1/admin/events/*/refunds` to orders, `/v1/admin/reports` and `/v1/admin/audit/retries` to reporting, the rest of `/v1/admin/events` and `/v1/admin/audit` to catalog and the rest of `/v1/admin`, with `/v1/admin/audit/businesses`, to auth, which checks the token itself |
| `role:service` | a `client_credentials` token | inventory's gRPC service (orders) |
| `google` | a Google-signed OIDC token for this service, from the invoker account | `/internal/pubsub/*` and `/internal/tick` on GCP (ADR 0009) |

The sidecar sets `X-User-Id`, `X-User-Roles`, `X-Business-Id` for a member and, since F6 slice (b), `X-User-Email` from the token's `email` claim; it drops any of these a client sends.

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
    - durable pull consumers with explicit ack, `MaxDeliver=5` and 1/5/15/30 s backoff, then a dead-letter subject. `reporting` lists those, and an admin can send one again (ADR 0015).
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

### Taking an event off sale (phase 13, ADR 0014)

```mermaid
sequenceDiagram
    autonumber
    actor A as Admin
    participant C as catalog
    participant N as JetStream CATALOG
    participant I as inventory
    participant P as Seat maps open on the event
    A->>C: POST /v1/admin/events/{id}/unpublish {reason}
    Note over C: one transaction:<br/>published → draft, audit row,<br/>outbox catalog.event.unpublished
    C-->>A: 200, the event as a draft
    C-)N: catalog.event.unpublished
    N-)I: at least once
    Note over I: 1. close the event: new holds are 404,<br/>one already under way is refused at its commit
    Note over I: 2. release the open holds (inbox row);<br/>sold seats stay sold
    I-)P: the freed seats, through notifier's event channel
```

The public reads answer 404 for the event from catalog's commit on (a copy cached at the edge can live for its `s-maxage`, 60 s). A paid order still names it, from its own snapshot. Publishing it again reopens the same seats.

Cancelling (C23) takes the same path with `catalog.event.cancelled`, and differs in two ways: the public read keeps answering, `cancelled` with the reason, and nothing publishes the event again. Orders hears it too, refunds every paid order of the event, and ends the ones still waiting for payment:

```mermaid
sequenceDiagram
    participant C as catalog
    participant N as NATS
    participant O as orders
    participant P as payments
    participant B as buyer (through notifier)
    C-)N: catalog.event.cancelled {reason}
    N-)O: at least once
    Note over O: record it in cancelled_events (inbox row),<br/>wake the refund worker
    loop batches of 50 paid orders, SKIP LOCKED
        Note over O: one transaction: refunding (or refunded, if free),<br/>cause and reason, outbox rows
        O-)P: orders.refund.requested, reason event_cancelled
        P-)O: payments.payment.refunded, once per payment
        O-)B: orders.order.refunded, with the admin's reason
    end
    loop batches of 50 waiting orders, SKIP LOCKED
        Note over O: one transaction: expired, outbox row
        O-)P: orders.order.expired: close the payment page
        O-)B: orders.order.expired
    end
```

The worker also runs every 5 s (on GCP, with each tick), which finds an order whose payment landed after the cancel. Whoever paid just before the page closed is refunded by the saga, with the cancel as the cause. `GET /v1/admin/events/{id}/refunds` counts them: paid orders, refunded, in progress. The gateway sends that one path to orders and the rest of `/v1/admin/events` to catalog.

### How a payment on the provider's page ends

The order's states are the next section's. The payment has its own, in `payments`, and they move only on the provider's word: a signed webhook, or its answer when `payments` asks. Never on the buyer's return, and never on our clock (phase 17, slices (a) and (b), [ADR 0016](adr/0016-one-provider-adapter-and-a-stand-in.md)).

```mermaid
stateDiagram-v2
    direction LR
    [*] --> pending: orders.order.placed<br/>with a checkout
    pending --> succeeded: signed webhook,<br/>or found by asking
    pending --> expired: the order expired and<br/>the provider closed the page
    expired --> succeeded: money that still arrived
    succeeded --> refunding: orders.refund.requested
    refunding --> refunded: the provider says<br/>the money went back
    refunding --> refund_failed: it says it could not
    refunded --> refund_failed: it came back later
    refund_failed --> refunding: refunded again<br/>from its dashboard
    refund_failed --> refunded: the same, at once
    refunded --> [*]
```

| What goes wrong | What catches it | What the buyer gets |
| --- | --- | --- |
| The webhook comes 20 times, or in the wrong order | The inbox row and the payment's row lock: one payment, one message | Their tickets, once |
| It is forged, altered or over 5 minutes old | The signature over the raw body, before any parsing or database | Nothing changes |
| A flood of them | Their own budget at the gateway, so buyers' writes keep theirs | Nothing changes |
| It never comes | The check asks the provider about payments that waited over 60 s: every 30 s, or with the 5-minute tick on GCP (20 s and 5 s in Compose) | Their tickets if the hold still lasts, else a refund |
| The buyer pays as the hold runs out | `payments` closes the page when the order expires. If they were first, the provider says so, the payment is settled and the saga refunds it | A refund that says why |
| The event is cancelled with buyers on the page | `orders` ends the waiting orders as `expired`, which closes their pages; who paid just before is refunded | Nothing to pay, or a refund that says why |
| The seats were given back before the money came | `ConfirmHold` says no | A refund that says why |
| The provider holds a refund for days | The payment stays `refunding` until a webhook says it is done; the check asks after 60 s and then hourly | "Refunding", and "Refunded" only when the money went back |
| A refund fails, even after it succeeded | The payment becomes `refund_failed`, logged as an error; the owner refunds it from the provider's dashboard and its webhook closes it. Problems lists it at once | Nothing new until it is refunded again |
| The provider is down | The message is retried, then dead-lettered into the admin's Problems; the check still ends the payment | The same, later |

`payments_settled_total` counts each payment by who found it: `webhook`, `check` or `close`. Nearly all should be `webhook`; a share of the others that grows means webhooks are not arriving.

One gap stays: a refund that fails after it succeeded is only known by its webhook, since the check does not ask about finished refunds.

### The payment saga (choreography, ADR 0007)

```mermaid
stateDiagram-v2
    direction LR
    [*] --> awaiting_payment: POST /v1/orders<br/>hold over gRPC, outbox orders.order.placed
    [*] --> pending: POST /v1/orders with a total of 0<br/>(a 100% referral code, C18)
    pending --> paid: ConfirmHold at once,<br/>no payments call
    pending --> expired: the hold had lapsed
    awaiting_payment --> paid: payments.payment.succeeded<br/>ConfirmHold
    awaiting_payment --> cancelled: payments.payment.failed<br/>ReleaseHold (kept if from the buyer's hold)
    awaiting_payment --> expired: hold lapsed (sweeper),<br/>or event cancelled
    awaiting_payment --> refunding: succeeded, but the hold was lost
    paid --> refunding: event cancelled (C23)
    paid --> refunded: event cancelled, total 0
    refunding --> refunded: payments.payment.refunded
    paid --> [*]
    cancelled --> [*]
    expired --> [*]
    refunded --> [*]
```

Each final state emits `orders.order.<state>`, which the notifier pushes to the buyer. A free order (phase 15, C18) never reaches `payments`: it is written `pending` with no `orders.order.placed`, its hold is confirmed in the same request, and it is published as `orders.order.paid` with no `paymentId` and its `referral` (code, discount, tickets), which `promotions` keeps. A replay of the request finishes a `pending` one the same way.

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
- **Images** ([ADR 0012](adr/0012-container-images-smaller-faster-hardened.md)): ten images for seventeen application containers (the auth image also runs auth-keygen and every sidecar); promotions joined in phase 15, reporting in phase 16 and psp-sandbox, which is never deployed, in phase 17.
  - Go: `golang` build → `distroless/static-debian13:nonroot`. Node: `node:22.24.0` build and production dependencies → `distroless/nodejs22-debian13:nonroot`, the same Node version. Python: `uv` installs the locked venv in a deps stage, the compiled extensions are stripped, and the runtime (`python:3.12.16-slim`, `apt-get upgrade`d, pip and ensurepip removed) is flattened from `scratch`, the venv and the project as separate layers.
  - Every base is pinned by digest. Every application container runs read-only with a `/tmp` tmpfs, `cap_drop: ALL` and `no-new-privileges` (`x-hardened` in Compose).
  - `make up` ends with `scripts/check-images.sh`, which fails when a container still runs an older build of its image.
  - CI builds with Buildx and a `type=gha` cache per service (`docker-compose.ci.yml`), then Trivy scans the images and Dockerfiles and keeps an SBOM per image. Dependabot proposes patches weekly with a 14-day cooldown; Python and Go minors and MongoDB are excluded (a new language, or a release that does not start on the runners).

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
gateway/   identity/ (auth + sidecar)   catalog/   inventory/   orders/   payments/   psp-sandbox/   notifier/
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
