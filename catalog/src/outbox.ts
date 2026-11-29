import { randomUUID } from 'node:crypto';
import type { Collection, Db } from 'mongodb';

/**
 * Transactional outbox.
 *
 * The problem it solves: "update the database, then publish to the broker"
 * is two writes to two systems. If the process dies between them, the state
 * changed but nobody hears about it (or the reverse). Instead, the event is
 * written to an `outbox` collection in the SAME transaction as the state
 * change, and a relay publishes it afterwards. Publishing is at-least-once:
 * the relay may publish a message twice (crash after publish, before marking
 * it sent), so consumers deduplicate by message id.
 */
export interface OutboxMessage {
  id: string; // = envelope id = Nats-Msg-Id = consumer inbox key
  subject: string;
  payload: unknown;
  /** W3C traceparent of the request that produced it, so the trace continues across the broker. */
  traceparent?: string | undefined;
  createdAt: Date;
}

export interface OutboxDoc {
  _id: string;
  subject: string;
  payload: unknown;
  traceparent?: string | undefined;
  status: 'pending' | 'sent';
  attempts: number;
  createdAt: Date;
  lockedUntil: Date;
  lockedBy?: string;
  sentAt?: Date;
}

export function newOutboxDoc(subject: string, id: string, payload: unknown, traceparent: string | undefined, now: Date): OutboxDoc {
  // lockedUntil in the past = claimable now.
  return { _id: id, subject, payload, traceparent, status: 'pending', attempts: 0, createdAt: now, lockedUntil: new Date(0) };
}

export interface OutboxStore {
  /** Leases up to `limit` pending messages for `leaseMs`, oldest first. */
  claim(owner: string, limit: number, leaseMs: number, now: Date): Promise<OutboxMessage[]>;
  markSent(id: string, owner: string, now: Date): Promise<void>;
}

export class MongoOutboxStore implements OutboxStore {
  readonly collection: Collection<OutboxDoc>;

  constructor(db: Db) {
    this.collection = db.collection<OutboxDoc>('outbox');
  }

  async ensureIndexes(): Promise<void> {
    await this.collection.createIndexes([
      { key: { status: 1, lockedUntil: 1, createdAt: 1 }, name: 'claimable' },
      // Sent messages are kept for a week for debugging, then expire.
      { key: { sentAt: 1 }, name: 'sent_ttl', expireAfterSeconds: 7 * 24 * 3600 },
    ]);
  }

  async claim(owner: string, limit: number, leaseMs: number, now: Date): Promise<OutboxMessage[]> {
    const out: OutboxMessage[] = [];
    // One atomic findOneAndUpdate per message: two relays can never lease
    // the same message at the same time.
    for (let i = 0; i < limit; i++) {
      const doc = await this.collection.findOneAndUpdate(
        { status: 'pending', lockedUntil: { $lte: now } },
        { $set: { lockedUntil: new Date(now.getTime() + leaseMs), lockedBy: owner }, $inc: { attempts: 1 } },
        { sort: { createdAt: 1 }, returnDocument: 'after' },
      );
      if (!doc) break;
      out.push({ id: doc._id, subject: doc.subject, payload: doc.payload, traceparent: doc.traceparent, createdAt: doc.createdAt });
    }
    return out;
  }

  async markSent(id: string, owner: string, now: Date): Promise<void> {
    await this.collection.updateOne({ _id: id, lockedBy: owner }, { $set: { status: 'sent', sentAt: now } });
  }
}

export interface Publisher {
  /** Resolves once the broker has durably stored the message. */
  publish(msg: OutboxMessage): Promise<{ duplicate: boolean }>;
}

export interface RelayOptions {
  store: OutboxStore;
  publisher: Publisher;
  batchSize?: number;
  leaseMs?: number;
  idleMs?: number;
  logger: { info: (o: object, m: string) => void; warn: (o: object, m: string) => void; error: (o: object, m: string) => void };
}

/** Moves outbox messages to the broker. Safe to run in every replica. */
export class Relay {
  readonly owner = `relay-${randomUUID().slice(0, 8)}`;
  private stopped = false;
  private loop: Promise<void> | undefined;
  private wake: (() => void) | undefined;

  constructor(private readonly o: RelayOptions) {}

  /** Publishes one batch; returns how many messages were published. */
  async runOnce(now: () => Date = () => new Date()): Promise<number> {
    const batch = await this.o.store.claim(this.owner, this.o.batchSize ?? 50, this.o.leaseMs ?? 30_000, now());
    let sent = 0;
    for (const msg of batch) {
      try {
        const { duplicate } = await this.o.publisher.publish(msg);
        await this.o.store.markSent(msg.id, this.owner, now());
        sent++;
        if (duplicate) this.o.logger.info({ id: msg.id }, 'outbox: broker reported duplicate (already published)');
      } catch (err) {
        // Leave it leased; it becomes claimable again when the lease expires.
        this.o.logger.warn({ err, id: msg.id }, 'outbox: publish failed, will retry');
      }
    }
    return sent;
  }

  start(): void {
    this.loop = (async () => {
      let backoff = 0;
      while (!this.stopped) {
        try {
          const n = await this.runOnce();
          backoff = 0;
          if (n === 0) await this.sleep(this.o.idleMs ?? 250);
        } catch (err) {
          backoff = Math.min((backoff || 250) * 2, 5_000);
          this.o.logger.error({ err, backoffMs: backoff }, 'outbox: relay iteration failed');
          await this.sleep(backoff);
        }
      }
    })();
  }

  /** Wakes the relay now instead of at the next poll (lower publish latency). */
  notify(): void {
    this.wake?.();
  }

  async stop(): Promise<void> {
    this.stopped = true;
    this.notify();
    await this.loop;
  }

  private sleep(ms: number): Promise<void> {
    return new Promise((resolve) => {
      const t = setTimeout(done, ms);
      function done() { clearTimeout(t); resolve(); }
      this.wake = done;
    });
  }
}
