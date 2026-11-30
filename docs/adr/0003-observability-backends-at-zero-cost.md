# ADR 0003 — Observability backends at zero cost

- Status: accepted for local; open for GCP (telemetry is off there until phase 10, see [ADR 0009](0009-gcp-cloud-run-and-pubsub.md))
- Date: 2026-11-29

## Context

The project goal includes running as cheaply as possible, free if we can. Services emit OpenTelemetry (OTLP) only, and the OTel Collector decides where telemetry goes. Swapping backends is therefore a collector config change, not a code change.

## Local (docker compose) — $0

The OTel Collector, Jaeger, Prometheus and Grafana are all open source and run on the developer's machine. They have no licence cost and no account. The only cost is local RAM and CPU.

## GCP — target $0 by staying inside free tiers

Prices are list prices, checked 2026-11-29. Re-check them before phase 9.

| Signal | Backend | Free allowance | Beyond it |
|---|---|---|---|
| Logs | Cloud Logging (Cloud Run ships stdout JSON automatically) | Logging free allotment per project (confirm the exact figure in phase 9) | ~$0.50/GiB |
| Traces | Cloud Trace (collector `googlecloud` exporter or OTLP endpoint) | first 2.5M spans per billing account / month | $0.20 per 1M spans |
| Metrics | **Grafana Cloud Free** (OTLP endpoint) | ~10k active series, 14-day retention | paid plan |

Metrics do not go to Cloud Monitoring. There, OTLP and Prometheus metrics are billed as Managed Service for Prometheus samples ($0.06 per 1M), and the pricing page lists no free allotment for them.

We do not self-host Jaeger, Prometheus or Grafana on GCP. Always-on instances cost money even when idle, which is the opposite of scale-to-zero Cloud Run.

## Guardrails that keep it free

- **Low-cardinality metrics:** labels are the route prefix, method, status class and upstream. Never IDs, query strings or users. This keeps us well under 10k series.
- **Head sampling in the cloud:** `OTEL_TRACES_SAMPLER=parentbased_traceidratio` with `OTEL_TRACES_SAMPLER_ARG=0.1`. Locally we sample 100%.
- **No noise:** health probes are not traced.
- **Short log retention:** keep the default; no extra log buckets.
- **A budget alert:** a GCP billing budget of $1 with email alerts, created by Terraform in phase 9.

## Consequences

- The code stays vendor-neutral (OTLP only). Moving to Cloud Monitoring or self-hosting later is a collector change.
- Grafana Cloud is a third-party account. Its OTLP token lives in Secret Manager and is never in the repo.
- Free-tier limits can change. This ADR is revisited before any `terraform apply`.
