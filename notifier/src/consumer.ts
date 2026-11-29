// JetStream consumer for orders.order.{paid,cancelled,expired,refunded}.
//
// Same recipe as every ticketmesh consumer: one durable pull consumer,
// explicit acks, MaxDeliver 5 with backoff, and anything that can never
// succeed goes to the DLQ stream (dlq.notifier.<subject>) and is terminated.
//
// The notification itself is the inbox row (_id = event id), so recording it
// and deduplicating it are one write. After a NEW notification is stored it
// is fanned out on core NATS (notifier.live.<buyer>) to every notifier
// instance; whichever holds the buyer's sockets pushes it. That live push is
// at-most-once; the history (GET /v1/notifications) is what is guaranteed.
import { ROOT_CONTEXT, SpanKind, SpanStatusCode, type TextMapGetter, propagation, trace } from '@opentelemetry/api';
import { AckPolicy, DeliverPolicy, type JetStreamClient, type JetStreamManager, StorageType } from '@nats-io/jetstream';
import { type MsgHdrs, headers as natsHeaders, nanos } from '@nats-io/transport-node';
import { OUTCOME_SUBJECTS, PoisonMessageError, parseOutcome, type Notification } from './events.js';
import type { NotificationStore } from './store.js';

export const ORDERS_STREAM = 'ORDERS';
export const DLQ_STREAM = 'DLQ';
export const DURABLE = 'notifier';
export const MAX_DELIVER = 5;
/** Delay before redelivery after the n-th failed attempt. */
export const BACKOFF_MS = [1_000, 5_000, 15_000, 30_000];
export const LIVE_PREFIX = 'notifier.live.';

export type Outcome = 'ack' | 'retry' | 'poison';

export interface Result {
  outcome: Outcome;
  messageId: string;
  duplicate: boolean;
  err?: unknown;
}

/** The core-NATS side of the fan-out. */
export interface LivePublisher {
  publish(subject: string, data: string): void;
}

// A buyer id becomes a subject token: refuse anything NATS would split or
// treat as a wildcard.
const SAFE_TOKEN = /^[A-Za-z0-9_-]{1,128}$/;

export function liveSubject(buyerId: string): string | null {
  return SAFE_TOKEN.test(buyerId) ? LIVE_PREFIX + buyerId : null;
}

function peekId(body: string): string {
  try {
    const id = (JSON.parse(body) as { id?: unknown }).id;
    return typeof id === 'string' ? id : '';
  } catch {
    return '';
  }
}

export class Processor {
  constructor(
    private readonly store: NotificationStore,
    private readonly live: LivePublisher,
  ) {}

  async process(subject: string, body: string): Promise<Result> {
    let n: Notification;
    try {
      n = parseOutcome(subject, body);
    } catch (err) {
      return { outcome: 'poison', messageId: peekId(body), duplicate: false, err };
    }
    try {
      const fresh = await this.store.record(n);
      if (fresh) {
        const s = liveSubject(n.buyerId);
        if (s) this.live.publish(s, JSON.stringify(n));
      }
      return { outcome: 'ack', messageId: n.id, duplicate: !fresh };
    } catch (err) {
      // The database is down or slow: nothing was written, try again later.
      return { outcome: err instanceof PoisonMessageError ? 'poison' : 'retry', messageId: n.id, duplicate: false, err };
    }
  }
}

/** A transient failure on the last allowed delivery is poison. */
export function decide(outcome: Outcome, delivered: number): Outcome {
  return outcome === 'retry' && delivered >= MAX_DELIVER ? 'poison' : outcome;
}

export function backoff(delivered: number): number {
  return BACKOFF_MS[Math.min(Math.max(delivered, 1) - 1, BACKOFF_MS.length - 1)] ?? 30_000;
}

/** The parts of a JetStream message the handler uses. */
export interface ConsumedMsg {
  readonly subject: string;
  readonly data: Uint8Array;
  readonly headers?: MsgHdrs | undefined;
  readonly info: { readonly deliveryCount: number };
  ack(): void;
  nak(millis?: number): void;
  term(reason?: string): void;
}

export interface DeadLetterPublisher {
  publish(subject: string, data: Uint8Array, opts: { headers: MsgHdrs; timeout: number }): Promise<unknown>;
}

// NATS header names are case-sensitive, and the Python producers write
// "traceparent" lowercase: look headers up ignoring case.
const headerGetter: TextMapGetter<MsgHdrs | undefined> = {
  keys: (h) => (h ? h.keys() : []),
  get: (h, key) => {
    if (!h) return undefined;
    for (const k of h.keys()) if (k.toLowerCase() === key.toLowerCase()) return h.get(k);
    return undefined;
  },
};

const tracer = trace.getTracer('notifier-consumer');
const decoder = new TextDecoder();

export interface Logger {
  info(obj: object, msg: string): void;
  warn(obj: object, msg: string): void;
  error(obj: object, msg: string): void;
}

export async function handle(msg: ConsumedMsg, processor: Processor, dlq: DeadLetterPublisher, log: Logger): Promise<Outcome> {
  const parent = propagation.extract(ROOT_CONTEXT, msg.headers, headerGetter);
  const delivered = msg.info.deliveryCount;
  return tracer.startActiveSpan(
    `${msg.subject} process`,
    { kind: SpanKind.CONSUMER, attributes: { 'messaging.system': 'nats', 'messaging.destination.name': msg.subject, 'messaging.nats.delivered': delivered } },
    parent,
    async (span) => {
      try {
        const res = await processor.process(msg.subject, decoder.decode(msg.data));
        const outcome = decide(res.outcome, delivered);
        span.setAttributes({ 'messaging.message.id': res.messageId, 'ticketmesh.outcome': outcome, 'ticketmesh.duplicate': res.duplicate });
        const fields = { message_id: res.messageId, subject: msg.subject, delivered };
        if (outcome === 'ack') {
          log.info(fields, res.duplicate ? 'duplicate delivery ignored' : 'notification recorded');
          msg.ack();
          return outcome;
        }
        if (res.err instanceof Error) span.recordException(res.err);
        if (outcome === 'retry') {
          const delay = backoff(delivered);
          log.warn({ ...fields, err: String(res.err), in_ms: delay }, 'transient failure, will retry');
          msg.nak(delay);
          return outcome;
        }
        span.setStatus({ code: SpanStatusCode.ERROR, message: 'dead-lettered' });
        try {
          await deadLetter(msg, res, dlq);
        } catch (err) {
          // Could not park it: leave it for redelivery rather than lose it.
          log.error({ ...fields, err: String(err) }, 'dead-letter publish failed');
          msg.nak(BACKOFF_MS[BACKOFF_MS.length - 1]);
          return 'retry';
        }
        log.error({ ...fields, err: String(res.err) }, 'message dead-lettered');
        msg.term();
        return outcome;
      } finally {
        span.end();
      }
    },
  );
}

async function deadLetter(msg: ConsumedMsg, res: Result, dlq: DeadLetterPublisher): Promise<void> {
  const h = natsHeaders();
  for (const k of msg.headers?.keys() ?? []) {
    if (k.toLowerCase() !== 'nats-msg-id') h.set(k, msg.headers?.get(k) ?? '');
  }
  h.set('Ticketmesh-Error', String(res.err).slice(0, 512));
  h.set('Ticketmesh-Original-Subject', msg.subject);
  await dlq.publish(`dlq.${DURABLE}.${msg.subject}`, msg.data, { headers: h, timeout: 5_000 });
}

/** Creates the DLQ stream if needed and waits for ORDERS (orders creates it). */
export async function ensureStreams(jsm: JetStreamManager, stopping: () => boolean, log: Logger): Promise<boolean> {
  const dlq = { name: DLQ_STREAM, subjects: ['dlq.>'], storage: StorageType.File, max_age: nanos(14 * 24 * 3600 * 1000) };
  try {
    await jsm.streams.info(DLQ_STREAM);
    await jsm.streams.update(DLQ_STREAM, dlq);
  } catch {
    await jsm.streams.add(dlq);
  }
  while (!stopping()) {
    try {
      await jsm.streams.info(ORDERS_STREAM);
      return true;
    } catch {
      log.warn({ stream: ORDERS_STREAM }, 'waiting for stream');
      await new Promise((r) => setTimeout(r, 2_000));
    }
  }
  return false;
}

/** Runs the durable consumer until stop(). */
export class Runner {
  private stopping = false;
  private messages: { close(): Promise<void | Error>; [Symbol.asyncIterator](): AsyncIterator<ConsumedMsg> } | undefined;
  private done: Promise<void> | undefined;
  /** Counts as running from start(), including while it waits for ORDERS. */
  running = false;

  constructor(
    private readonly jsm: JetStreamManager,
    private readonly js: JetStreamClient,
    private readonly processor: Processor,
    private readonly log: Logger,
  ) {}

  start(): void {
    this.running = true;
    this.done = this.run().finally(() => {
      this.running = false;
    });
    this.done.catch((err: unknown) => this.log.error({ err: String(err) }, 'consumer stopped with an error'));
  }

  private async run(): Promise<void> {
    if (!(await ensureStreams(this.jsm, () => this.stopping, this.log))) return;
    await this.jsm.consumers.add(ORDERS_STREAM, {
      durable_name: DURABLE,
      filter_subjects: [...OUTCOME_SUBJECTS],
      ack_policy: AckPolicy.Explicit,
      deliver_policy: DeliverPolicy.All,
      ack_wait: nanos(30_000),
      max_deliver: MAX_DELIVER,
      max_ack_pending: 64,
    });
    if (this.stopping) return;
    const consumer = await this.js.consumers.get(ORDERS_STREAM, DURABLE);
    const messages = await consumer.consume({ max_messages: 16 });
    this.messages = messages;
    this.log.info({ stream: ORDERS_STREAM, durable: DURABLE }, 'consuming');
    for await (const m of messages) {
      await handle(m, this.processor, this.js, this.log);
    }
  }

  /** Stops pulling; the message in hand is finished first. */
  async stop(): Promise<void> {
    this.stopping = true;
    await this.messages?.close();
    await this.done?.catch(() => {});
  }
}
