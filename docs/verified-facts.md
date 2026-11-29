# Verified facts

Only numbers produced by a command in this repo go here, with date, machine and command. Nothing below is an estimate.

## Measured

_None yet._

## Pending runs

| Metric | Command | Phase |
|---|---|---|
| N concurrent holds on one seat → exactly 1 | `go test -race -run Concurrent ./inventory/...` | 5 |
| 50 concurrent identical `Idempotency-Key` → 1 order | `poetry run pytest -k idempotency` | 6 |
| Hold path p50/p99 and throughput | `k6 run load/hold.js` | 8 |
