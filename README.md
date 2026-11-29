# ticketmesh

[English](#english) · [Español](#español)

## English

A distributed ticketing backend for flash sales, built from scratch as a learning and portfolio project. The services are written in Go, Python and Node/TypeScript. Data lives in Postgres, Redis and the MongoDB API. Services talk over REST, gRPC and NATS JetStream, with an auth sidecar in front of each one, OpenTelemetry for observability, and Terraform for GCP.

- [Spec](docs/spec.md) · [Architecture](docs/architecture.md) · [Phased plan](docs/plan.md) · [ADRs](docs/adr/) · [Verified facts](docs/verified-facts.md)

### Status

Phases 1 and 2 are done.
- **gateway (Go):**
  - prefix routing, request IDs, timeouts, body limits;
  - JSON logs with `trace_id`;
  - health and readiness, graceful shutdown;
  - OpenTelemetry traces and metrics; the gateway starts its own trace and links the client's.
- **catalog (Node/TS + MongoDB):** create, get and list events with keyset pagination, instrumented with OpenTelemetry.
- **Observability (local, free):** OTel Collector → Jaeger ([localhost:16686](http://localhost:16686)), Prometheus ([localhost:9090](http://localhost:9090)) and Grafana ([localhost:3000](http://localhost:3000)). [ADR 0003](docs/adr/0003-observability-backends-at-zero-cost.md) covers keeping cloud costs at zero.

### Run it

```bash
make up                 # gateway on http://localhost:8080
make e2e                # e2e tests through the gateway
make test               # unit tests
make test-catalog-it    # catalog integration tests on a throwaway MongoDB
make down
```

### Commits

[Conventional Commits](https://www.conventionalcommits.org/) are enforced by commitlint, through a local hook and in CI. Run `git config core.hooksPath .githooks` once after cloning.

## Español

Backend distribuido de venta de entradas con flash sales, construido desde cero como proyecto de aprendizaje y portfolio. Los servicios están en Go, Python y Node/TypeScript. Los datos viven en Postgres, Redis y la API de MongoDB. Los servicios se comunican por REST, gRPC y NATS JetStream, con un sidecar de auth delante de cada uno, OpenTelemetry para observabilidad y Terraform para GCP.

- [Spec](docs/spec.md) · [Arquitectura](docs/architecture.md) · [Plan por fases](docs/plan.md) · [ADRs](docs/adr/) · [Hechos verificados](docs/verified-facts.md)

### Estado

Las fases 1 y 2 están listas.
- **gateway (Go):**
  - ruteo por prefijo, request IDs, timeouts, límite de body;
  - logs JSON con `trace_id`;
  - health y readiness, apagado ordenado;
  - trazas y métricas OpenTelemetry; el gateway inicia su propia traza y enlaza la del cliente.
- **catalog (Node/TS + MongoDB):** crear, obtener y listar eventos con paginación por cursor, instrumentado con OpenTelemetry.
- **Observabilidad (local, gratis):** OTel Collector → Jaeger ([localhost:16686](http://localhost:16686)), Prometheus ([localhost:9090](http://localhost:9090)) y Grafana ([localhost:3000](http://localhost:3000)). El [ADR 0003](docs/adr/0003-observability-backends-at-zero-cost.md) explica cómo mantener el costo en la nube en cero.

### Correrlo

```bash
make up                 # gateway en http://localhost:8080
make e2e                # tests e2e a través del gateway
make test               # tests unitarios
make test-catalog-it    # integración del catálogo con un MongoDB desechable
make down
```

### Commits

Conventional Commits, validados con commitlint en un hook local y en CI. Corre `git config core.hooksPath .githooks` una vez después de clonar.
