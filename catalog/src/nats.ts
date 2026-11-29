import { ROOT_CONTEXT, SpanKind, SpanStatusCode, propagation, trace } from '@opentelemetry/api';
import { type JetStreamClient, type JetStreamManager, StorageType, jetstream, jetstreamManager } from '@nats-io/jetstream';
import { type NatsConnection, connect, headers, nanos } from '@nats-io/transport-node';
import type { OutboxMessage, Publisher } from './outbox.js';

/** The catalog owns the CATALOG stream: every subject under catalog.> */
export const CATALOG_STREAM = 'CATALOG';

const tracer = trace.getTracer('catalog-outbox');

export class NatsPublisher implements Publisher {
  private constructor(
    private readonly nc: NatsConnection,
    private readonly js: JetStreamClient,
  ) {}

  static async connect(servers: string, name = 'catalog'): Promise<NatsPublisher> {
    const nc = await connect({ servers, name, maxReconnectAttempts: -1 });
    const jsm = await jetstreamManager(nc);
    await ensureStream(jsm);
    return new NatsPublisher(nc, jetstream(nc));
  }

  async publish(msg: OutboxMessage): Promise<{ duplicate: boolean }> {
    // Continue the trace of the request that wrote the outbox row.
    const parent = msg.traceparent ? propagation.extract(ROOT_CONTEXT, { traceparent: msg.traceparent }) : ROOT_CONTEXT;
    return tracer.startActiveSpan(
      `${msg.subject} publish`,
      { kind: SpanKind.PRODUCER, attributes: { 'messaging.system': 'nats', 'messaging.destination.name': msg.subject, 'messaging.message.id': msg.id } },
      parent,
      async (span) => {
        try {
          const h = headers();
          const carrier: Record<string, string> = {};
          propagation.inject(trace.setSpan(parent, span), carrier);
          for (const [k, v] of Object.entries(carrier)) h.set(k, v);
          // msgID = Nats-Msg-Id: JetStream drops a second publish with the same
          // id inside the stream's duplicate window (layer 1 of dedup).
          const ack = await this.js.publish(msg.subject, JSON.stringify(msg.payload), { msgID: msg.id, headers: h, timeout: 5_000 });
          span.setAttribute('messaging.nats.duplicate', ack.duplicate);
          return { duplicate: ack.duplicate };
        } catch (err) {
          span.recordException(err as Error);
          span.setStatus({ code: SpanStatusCode.ERROR });
          throw err;
        } finally {
          span.end();
        }
      },
    );
  }

  async ping(): Promise<void> {
    await this.nc.flush();
  }

  async close(): Promise<void> {
    await this.nc.drain();
  }
}

async function ensureStream(jsm: JetStreamManager): Promise<void> {
  const config = {
    name: CATALOG_STREAM,
    subjects: ['catalog.>'],
    storage: StorageType.File,
    duplicate_window: nanos(2 * 60 * 1000),
    max_age: nanos(7 * 24 * 3600 * 1000),
  };
  try {
    await jsm.streams.info(CATALOG_STREAM);
    await jsm.streams.update(CATALOG_STREAM, config);
  } catch {
    await jsm.streams.add(config);
  }
}
