# Contracts

The source of truth for messages between services. Producers and consumers each run contract tests against these files:
- the producer validates what it emits;
- the consumer decodes the shared example and validates its own fixtures.

| Subject | Schema | Producer | Consumers |
|---|---|---|---|
| `catalog.event.published` | [`events/catalog.event.published.v1.schema.json`](events/catalog.event.published.v1.schema.json) | catalog | inventory |
| `orders.order.placed` | [`events/orders.order.placed.v1.schema.json`](events/orders.order.placed.v1.schema.json) | orders | payments |
| `orders.order.paid` | [`events/orders.order.paid.v1.schema.json`](events/orders.order.paid.v1.schema.json) | orders | notifier |
| `orders.order.cancelled` | [`events/orders.order.cancelled.v1.schema.json`](events/orders.order.cancelled.v1.schema.json) | orders | notifier |
| `orders.order.expired` | [`events/orders.order.expired.v1.schema.json`](events/orders.order.expired.v1.schema.json) | orders | notifier |
| `orders.order.refunded` | [`events/orders.order.refunded.v1.schema.json`](events/orders.order.refunded.v1.schema.json) | orders | notifier |
| `orders.refund.requested` | [`events/orders.refund.requested.v1.schema.json`](events/orders.refund.requested.v1.schema.json) | orders | payments |
| `payments.payment.succeeded` | [`events/payments.payment.succeeded.v1.schema.json`](events/payments.payment.succeeded.v1.schema.json) | payments | orders |
| `payments.payment.failed` | [`events/payments.payment.failed.v1.schema.json`](events/payments.payment.failed.v1.schema.json) | payments | orders |
| `payments.payment.refunded` | [`events/payments.payment.refunded.v1.schema.json`](events/payments.payment.refunded.v1.schema.json) | payments | orders |
| `inventory.availability.changed` | [`events/inventory.availability.changed.v1.schema.json`](events/inventory.availability.changed.v1.schema.json) | inventory | notifier (public channel per event, C3; f3) |

gRPC: [`proto/ticketmesh/inventory/v1/inventory.proto`](proto/ticketmesh/inventory/v1/inventory.proto) is served by inventory and called by orders. `buf lint` and `buf breaking` guard it.

## Rules

- **The envelope is CloudEvents 1.0 in structured JSON mode.** `id` is unique per occurrence. It is also the NATS `Nats-Msg-Id`, used for publisher dedup, and the consumer's inbox key, used for effect dedup.
- **Trace context travels in transport headers** (`traceparent`), never in the body.
- **Versions are immutable.** A backward-compatible change, meaning a new optional field, edits `v1`. Anything else (a removed or renamed field, a stricter rule) is a new `v2` file, and producers emit both until every consumer has moved. A looser rule on a field consumers read (for example `seatIds` allowed empty, phase 12) edits `v1` only once every consumer accepts it: the consumers change first, or in the same commit when they all live in this repo.
- **Consumers reject what they cannot trust.** A message that fails validation is poison: it goes to the dead-letter subject and is never retried.
