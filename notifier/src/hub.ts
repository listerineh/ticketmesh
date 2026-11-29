import type { Notification } from './events.js';

/** The part of a WebSocket the hub needs; `ws` sockets fit. */
export interface Socket {
  readonly readyState: number;
  send(data: string): void;
  close(code?: number, reason?: string): void;
}

const OPEN = 1;

/**
 * Live connections on THIS instance, by buyer. Each instance receives every
 * live notification (core NATS fan-out) and pushes to the sockets it holds,
 * so it does not matter which replica a buyer's socket landed on.
 */
export class Hub {
  private readonly sockets = new Map<string, Set<Socket>>();

  constructor(private readonly maxPerBuyer: number) {}

  /** Registers a socket; false when the buyer already has too many. */
  add(buyerId: string, socket: Socket): boolean {
    const set = this.sockets.get(buyerId) ?? new Set<Socket>();
    if (set.size >= this.maxPerBuyer) return false;
    set.add(socket);
    this.sockets.set(buyerId, set);
    return true;
  }

  remove(buyerId: string, socket: Socket): void {
    const set = this.sockets.get(buyerId);
    if (!set) return;
    set.delete(socket);
    if (set.size === 0) this.sockets.delete(buyerId);
  }

  /** Pushes to every open socket of the buyer; returns how many got it. */
  push(n: Notification): number {
    const payload = JSON.stringify({ type: 'notification', notification: n });
    let sent = 0;
    for (const s of this.sockets.get(n.buyerId) ?? []) {
      if (s.readyState === OPEN) {
        s.send(payload);
        sent++;
      }
    }
    return sent;
  }

  get connections(): number {
    let n = 0;
    for (const set of this.sockets.values()) n += set.size;
    return n;
  }

  /** Graceful shutdown: 1001 "going away" tells clients to reconnect elsewhere. */
  closeAll(): void {
    for (const set of this.sockets.values()) for (const s of set) s.close(1001, 'server shutting down');
    this.sockets.clear();
  }
}
