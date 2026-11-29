import type { Notification } from '../src/events.js';
import type { NotificationStore } from '../src/store.js';

/** In-memory store with the same contract as MongoNotificationStore. */
export class MemoryStore implements NotificationStore {
  readonly notifications = new Map<string, Notification>();
  readonly tickets = new Map<string, { buyerId: string; expiresAt: number }>();
  failWith: Error | null = null;
  private n = 0;

  async record(n: Notification): Promise<boolean> {
    if (this.failWith) throw this.failWith;
    if (this.notifications.has(n.id)) return false;
    this.notifications.set(n.id, n);
    return true;
  }

  async list(buyerId: string, limit: number): Promise<Notification[]> {
    return [...this.notifications.values()]
      .filter((x) => x.buyerId === buyerId)
      .sort((a, b) => b.at.localeCompare(a.at))
      .slice(0, limit);
  }

  async issueTicket(buyerId: string, ttlMs: number, now = new Date()): Promise<string> {
    const ticket = `${'t'.repeat(40)}${String(++this.n).padStart(3, '0')}`;
    this.tickets.set(ticket, { buyerId, expiresAt: now.getTime() + ttlMs });
    return ticket;
  }

  async redeemTicket(ticket: string, now = new Date()): Promise<string | null> {
    const t = this.tickets.get(ticket);
    this.tickets.delete(ticket);
    return t && t.expiresAt > now.getTime() ? t.buyerId : null;
  }

  async ping(): Promise<void> {}
}

export function notification(over: Partial<Notification> = {}): Notification {
  return {
    id: '11111111-1111-4111-8111-111111111111',
    buyerId: 'buyer-1',
    orderId: '9b2e4c6a-1d3f-4a5b-8c7d-0e1f2a3b4c5d',
    kind: 'paid',
    at: '2027-01-10T15:04:08Z',
    eventId: '7c9e6679-7425-40de-944b-e07fc1f90ae7',
    seatIds: ['platea-A-1'],
    totalCents: 5000,
    currency: 'USD',
    paymentId: '6e3b2a1c-9d8f-5a4b-8c7d-1e2f3a4b5c6d',
    ...over,
  };
}
