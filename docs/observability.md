# Observability: dashboards, queries and traces

Every service sends traces and metrics over OTLP to the OpenTelemetry Collector. The collector forwards traces to **Jaeger** and exposes metrics for **Prometheus**, and **Grafana** reads both. No service knows where its telemetry ends up: that is decided in [`observability/otel-collector/config.yaml`](../observability/otel-collector/config.yaml).

| Tool | URL | What it is for |
|---|---|---|
| Grafana | <http://localhost:3000> | The dashboards. **Explore** runs ad hoc PromQL and searches traces. No login. |
| Jaeger | <http://localhost:16686> | Search and open traces: one request across the gateway, sidecars, services, NATS, gRPC and the databases. |
| Prometheus | <http://localhost:9090> | Raw PromQL, targets (`Status → Targets`): there is one target, the collector. |

All three are bound to `127.0.0.1` and start with `make up`.

## Start: make some traffic

An idle stack shows flat lines. Either run the e2e suite, which exercises every route, the saga and both sockets in about 50 s:

```bash
make e2e
```

or a load test (k6 in Docker, a few minutes): `make load` (holds), `make load-availability`, `make load-orders`, `make load-live`, `make load-studio`, `make load-discovery`. TicketStudio against this stack (`E2E_GATEWAY=real`) is traffic too.

## Dashboards

Grafana → **Dashboards → ticketmesh**. They are provisioned from [`observability/grafana/provisioning/dashboards/json/`](../observability/grafana/provisioning/dashboards/json/): edit the JSON there and Grafana picks it up within 30 s. Grafana cannot save them from the UI on purpose; to change one, edit it in the UI, then **Export → JSON** and paste it into the file.

**ticketmesh · Services**

- *At the gateway*: requests per second, the share of 5xx, p95 latency, and requests refused by the rate limiter. By route: request rate by status, p50 and p95 latency. How long the gateway waited on each upstream (a sidecar), and 429s by class (`read`, `write`, `visit`, `webhook`).
- *Per service* (pick services at the top; sidecars are left out of the list): requests per second, 5xx and 4xx per second, p95 and p99 latency, p95 by route. A 4xx is usually the product working, such as a seat taken, a limit reached or a missing token. A 5xx is a failure. Clicking a series offers **Search these traces in Jaeger** for that service.
- *Traces*: the latest 20 traces through the gateway. Click a trace ID to open it.

**ticketmesh · Saga and events**

- What each consumer (inventory, orders, payments) did with its messages: handled, **retry** (transient, comes back later), **poison** (failed validation, dead-lettered, never retried; anything above 0 needs a look), and duplicates the inbox skipped.
- Messages by subject and outcome, for example `payments.payment.failed ack`.
- The HTTP calls that start the saga: `POST /v1/inventory/holds` and `POST /v1/orders` by status (201, a replay's 200, 409, 422).

## PromQL you can paste

Put these in Grafana **Explore** (data source *Prometheus*) or in Prometheus' own query page. In Explore `$__rate_interval` works; in Prometheus use a window such as `1m`.

```promql
# Requests per second per service
sum by (job) (rate(http_server_request_duration_seconds_count[1m]))

# p95 latency per service, in seconds (WebSocket sessions left out: they last as long as the socket)
histogram_quantile(0.95, sum by (job, le) (rate(http_server_request_duration_seconds_bucket{http_upgrade=""}[1m])))

# p95 of one service by route
histogram_quantile(0.95, sum by (http_route, le) (rate(http_server_request_duration_seconds_bucket{job="inventory",http_upgrade=""}[1m])))

# Share of 5xx at the gateway
sum(rate(http_server_request_duration_seconds_count{job="gateway",http_response_status_code=~"5.."}[1m]))
  / sum(rate(http_server_request_duration_seconds_count{job="gateway"}[1m]))

# Seats already taken: holds refused with 409 per second
sum(rate(http_server_request_duration_seconds_count{job="inventory",http_route="/v1/inventory/holds",http_response_status_code="409"}[1m]))

# How long the gateway waits on each upstream, p95
histogram_quantile(0.95, sum by (server_address, le) (rate(http_client_request_duration_seconds_bucket{job="gateway"}[1m])))

# Consumers: messages per second by outcome (ack, retry, poison)
sum by (job, outcome) (rate({__name__=~"inventory_messages_total|orders_messages_total|payments_messages_total"}[1m]))

# Payments on the provider's page by who found them: `check` growing means webhooks are being lost
sum by (by) (increase(payments_settled_total[1h]))

# Rate limiter: 429s per second by class
sum by (class) (rate(gateway_ratelimit_rejected_total[1m]))

# Open MongoDB connections (catalog, notifier)
sum by (job) (db_client_connection_count)
```

**Labels.** `job` is the service (`service.name`): `gateway`, `auth`, `catalog`, `inventory`, `orders`, `payments`, `notifier`, and each `*-sidecar`. HTTP metrics follow the stable OpenTelemetry conventions in every service: `http_server_request_duration_seconds` with `http_request_method`, `http_route` and `http_response_status_code`. The Python services opt in with `OTEL_SEMCONV_STABILITY_OPT_IN=http` (Compose), so their metrics have the same names as the Go and Node services. The gateway's `http_route` is the upstream prefix (`/v1/inventory`); each service has its own routes (`/v1/inventory/holds/{id}`). The gateway and the sidecars label a WebSocket session `http_upgrade="websocket"`: its duration is how long the socket stayed open, so every latency query here filters `http_upgrade=""`.

## Traces

**From a request to its trace.** Every answer from the gateway carries `X-Trace-Id`:

```bash
curl -si localhost:8080/v1/events | grep -i x-trace-id
```

Open `http://localhost:16686/trace/<that id>`, or paste the ID into Grafana **Explore → Jaeger → TraceID**.

**Searching.** In Jaeger choose a service (`gateway` sees everything that came in from outside) and an operation, such as `POST /v1/orders`. Filter by tags: `error=true` gives failed spans, and `http.response.status_code=409` gives seats already taken. *Min Duration* finds slow requests.

**What one checkout looks like.** An order for seats is **one trace across five services**, about 77 spans. Measured on this stack after `make e2e`; open any `POST /v1/orders` trace of the gateway to see it:

1. `gateway POST /v1/orders`, then orders' sidecar (`authz POST /v1/orders`), then `orders POST /v1/orders` with its Postgres statements.
2. `InventoryService/HoldSeats` over gRPC, through inventory's sidecar to inventory.
3. `orders.order.placed publish`, then `payments orders.order.placed process`. A flaky provider shows here as several `process` spans: the retries.
4. `payments.payment.succeeded publish`, then `orders payments.payment.succeeded process`, then `InventoryService/ConfirmHold` over gRPC.
5. `orders.order.paid publish`, then `notifier orders.order.paid process` and `insert notifications`.

Trace context crosses NATS in message headers, so the consumers' spans are children in the same trace, not separate traces.

**What is not traced:** health probes (`/healthz`, `/readyz`), and a client's own `traceparent`. The gateway is a public endpoint, so a client's trace becomes a *link*, never the parent.

## Known limits

- **Jaeger is pinned at 2.20.0.** Jaeger 2.21 removed the v1 query API that Grafana's Jaeger data source still uses ([grafana-jaeger-datasource#87](https://github.com/grafana/grafana-jaeger-datasource/issues/87)). On a newer Jaeger, Grafana's health check and trace search answer 404, while Jaeger's own UI keeps working. Move up once that issue is fixed.
- A counter's first increment does not show as a rate. Prometheus needs two samples, and a series that appears already at 1, like the first retry, has none before it. Use `increase(...)` over a longer window, or the raw counter, for rare events.
- The notifier does not count the messages it consumes yet: its socket pushes show only as spans.
- There is no metric-to-trace jump through exemplars yet: from a panel, use *Search these traces in Jaeger*.
- Logs are JSON on stdout (`docker compose logs <service>`), each line with `trace_id`. There is no log store such as Loki yet.
