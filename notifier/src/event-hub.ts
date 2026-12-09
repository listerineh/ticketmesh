import type { Result } from './consumer.js';
import { parseAvailabilityChanged } from './events.js';
import type { Socket } from './hub.js';

/**
 * Anonymous sockets on THIS instance, by event (C3, TicketStudio slice f):
 * each hears every change to that event's seats and zones. The channel is
 * public and read-only, so what it needs is limits: at most `perIp` sockets
 * per client address and event (a page left open in a few tabs is fine, a
 * script opening hundreds is not), and `perInstance` in all, so one replica
 * cannot be exhausted. Each replica gets every change (core NATS fan-out).
 */
export class EventHub {
  private readonly sockets = new Map<string, Set<Socket>>();
  private readonly byIp = new Map<string, number>();
  private total = 0;

  constructor(private readonly limits: { perIp: number; perInstance: number }) {}

  private key = (eventId: string, ip: string) => `${eventId}|${ip}`;

  /** Whether one more socket fits, checked before the upgrade so a refusal is a plain 429. */
  admits(eventId: string, ip: string): boolean {
    return this.total < this.limits.perInstance && (this.byIp.get(this.key(eventId, ip)) ?? 0) < this.limits.perIp;
  }

  /** Registers a socket; false when it no longer fits (another took the place meanwhile). */
  add(eventId: string, ip: string, socket: Socket): boolean {
    if (!this.admits(eventId, ip)) return false;
    const set = this.sockets.get(eventId) ?? new Set<Socket>();
    set.add(socket);
    this.sockets.set(eventId, set);
    const k = this.key(eventId, ip);
    this.byIp.set(k, (this.byIp.get(k) ?? 0) + 1);
    this.total++;
    return true;
  }

  remove(eventId: string, ip: string, socket: Socket): void {
    const set = this.sockets.get(eventId);
    if (!set?.delete(socket)) return;
    if (set.size === 0) this.sockets.delete(eventId);
    const k = this.key(eventId, ip);
    const n = (this.byIp.get(k) ?? 1) - 1;
    if (n > 0) this.byIp.set(k, n);
    else this.byIp.delete(k);
    this.total--;
  }

  /** Sends one message to every open socket on the event; returns how many got it. */
  push(eventId: string, message: unknown): number {
    const set = this.sockets.get(eventId);
    if (!set) return 0;
    const payload = JSON.stringify(message);
    let sent = 0;
    for (const s of set) {
      if (s.readyState === 1) {
        s.send(payload);
        sent++;
      }
    }
    return sent;
  }

  get connections(): number {
    return this.total;
  }

  closeAll(): void {
    for (const set of this.sockets.values()) for (const s of set) s.close(1001, 'server shutting down');
    this.sockets.clear();
    this.byIp.clear();
    this.total = 0;
  }
}

/**
 * Passes one inventory.availability.changed message to its event's pages.
 * Always acked when it parses: a change is only worth sending now, so a
 * retry would deliver it stale. One that never parses is poison.
 */
export function forwardAvailability(events: EventHub, body: string, messageId = ''): Result {
  try {
    const change = parseAvailabilityChanged(body);
    events.push(change.eventId, { type: 'availability', availability: change });
    return { outcome: 'ack', messageId, duplicate: false };
  } catch (err) {
    return { outcome: 'poison', messageId, duplicate: false, err };
  }
}
