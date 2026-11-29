# Verified facts

Only numbers produced by a command in this repo go here, with date, machine and command. Nothing below is an estimate.

## Measured

- 2026-11-28, darwin/arm64, Docker Desktop, `mongo:8.0.4`: `make e2e` built both images, brought the stack to healthy (gateway healthy after 16.9 s, cold pull included), and passed 4 e2e tests (6 cases) through the gateway:
  - create, read and duplicate-slug 409;
  - keyset pagination with no duplicates;
  - error envelopes from gateway and catalog;
  - gateway readiness.

## Facts about the code (not performance claims)

- 2026-11-28, Go 1.27.4, darwin/arm64: the gateway unit suite passes with `-race`. It covers config, routing, proxy errors, middleware, readiness, and graceful shutdown with an in-flight request.
- 2026-11-28, Node 22.13.1: catalog typecheck is clean and 22 unit tests pass. The 4 integration tests against real MongoDB have not run locally yet; they run in CI (`MONGO_TEST_URL`).

## Pending runs

| Metric | Command | Phase |
|---|---|---|
| N concurrent holds on one seat → exactly 1 | `go test -race -run Concurrent ./inventory/...` | 5 |
| 50 concurrent identical `Idempotency-Key` → 1 order | `poetry run pytest -k idempotency` | 6 |
| Hold path p50/p99 and throughput | `k6 run load/hold.js` | 8 |
