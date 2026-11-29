import { createHash, randomBytes } from 'node:crypto';
import type { Collection, Db } from 'mongodb';
import type { Notification } from './events.js';

/** The notification log and the WebSocket tickets. */
export interface NotificationStore {
  /** Inserts once per event id. False when it was already recorded (redelivery). */
  record(n: Notification): Promise<boolean>;
  /** Newest first. */
  list(buyerId: string, limit: number): Promise<Notification[]>;
  /** Issues a single-use ticket for buyerId, valid for ttlMs. */
  issueTicket(buyerId: string, ttlMs: number, now?: Date): Promise<string>;
  /** Redeems a ticket: returns its buyer once, then never again. */
  redeemTicket(ticket: string, now?: Date): Promise<string | null>;
  ping(): Promise<void>;
}

interface NotificationDoc extends Omit<Notification, 'id' | 'at'> {
  _id: string;
  at: Date;
}

interface TicketDoc {
  _id: string; // sha256 of the ticket: a leaked database does not leak live tickets
  buyerId: string;
  expiresAt: Date;
}

const hash = (ticket: string) => createHash('sha256').update(ticket).digest('hex');

export class MongoNotificationStore implements NotificationStore {
  readonly notifications: Collection<NotificationDoc>;
  readonly tickets: Collection<TicketDoc>;

  constructor(private readonly db: Db) {
    this.notifications = db.collection<NotificationDoc>('notifications');
    this.tickets = db.collection<TicketDoc>('ws_tickets');
  }

  async ensureIndexes(): Promise<void> {
    await this.notifications.createIndex({ buyerId: 1, at: -1, _id: -1 }, { name: 'buyer_history' });
    // Housekeeping only: redeemTicket checks expiresAt itself, because TTL
    // deletion runs in the background, roughly once a minute.
    await this.tickets.createIndex({ expiresAt: 1 }, { name: 'ticket_ttl', expireAfterSeconds: 0 });
  }

  async record(n: Notification): Promise<boolean> {
    const { id, at, ...rest } = n;
    try {
      // _id = event id: the notification is its own inbox row, so the
      // effect and the dedup are one atomic write.
      await this.notifications.insertOne({ _id: id, ...rest, at: new Date(at) });
      return true;
    } catch (err) {
      if ((err as { code?: number }).code === 11000) return false; // duplicate key: seen before
      throw err;
    }
  }

  async list(buyerId: string, limit: number): Promise<Notification[]> {
    const docs = await this.notifications.find({ buyerId }).sort({ at: -1, _id: -1 }).limit(limit).toArray();
    return docs.map(({ _id, at, ...rest }) => ({ id: _id, ...rest, at: at.toISOString() }));
  }

  async issueTicket(buyerId: string, ttlMs: number, now = new Date()): Promise<string> {
    const ticket = randomBytes(32).toString('base64url');
    await this.tickets.insertOne({ _id: hash(ticket), buyerId, expiresAt: new Date(now.getTime() + ttlMs) });
    return ticket;
  }

  async redeemTicket(ticket: string, now = new Date()): Promise<string | null> {
    // findOneAndDelete is atomic: of two concurrent upgrades with the same
    // ticket, exactly one gets the buyer.
    const doc = await this.tickets.findOneAndDelete({ _id: hash(ticket), expiresAt: { $gt: now } });
    return doc?.buyerId ?? null;
  }

  async ping(): Promise<void> {
    await this.db.command({ ping: 1 });
  }
}
