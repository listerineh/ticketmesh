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

## Facts about the code (not performance claims)

- 2026-11-28, Go 1.27.4, darwin/arm64: the gateway unit suite passes with `-race`. It covers config, routing, proxy errors, middleware, readiness, and graceful shutdown with an in-flight request.
- 2026-11-29, Go 1.27.4, otelhttp v0.72.0, otel v1.47.0: gateway tracing tests pass with `-race`. A client `traceparent` does not become the parent of the server span. It is kept as a link, and the upstream receives the gateway's trace. The span name is the route prefix. Probes produce no spans, and `trace_id` / `span_id` appear in logs only inside a span.
- 2026-11-29, Node 22.13.1, darwin/arm64, `mongo:8.0.4` in Docker Desktop: `make test-catalog-it` passed all 26 catalog tests, 4 of them integration against real MongoDB, with none skipped. Those 4 prove:
  - BSON dates round-trip;
  - 10 concurrent creates with one slug give exactly 1 success and 9 `ConflictError`;
  - keyset pagination covers ties on `startsAt`;
  - the status query uses the `status_startsAt` index.

## Pending runs

| Metric | Command | Phase |
|---|---|---|
| N concurrent holds on one seat → exactly 1 | `go test -race -run Concurrent ./inventory/...` | 5 |
| 50 concurrent identical `Idempotency-Key` → 1 order | `poetry run pytest -k idempotency` | 6 |
| Hold path p50/p99 and throughput | `k6 run load/hold.js` | 8 |
