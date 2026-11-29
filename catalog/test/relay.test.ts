import { describe, expect, it } from 'vitest';
import { type OutboxMessage, type OutboxStore, Relay } from '../src/outbox.js';

const quiet = { info: () => {}, warn: () => {}, error: () => {} };

class FakeStore implements OutboxStore {
  pending: OutboxMessage[] = [];
  sent: string[] = [];
  async claim(_owner: string, limit: number): Promise<OutboxMessage[]> {
    return this.pending.splice(0, limit);
  }
  async markSent(id: string): Promise<void> {
    this.sent.push(id);
  }
}

function msg(id: string): OutboxMessage {
  return { id, subject: 'catalog.event.published', payload: { id }, createdAt: new Date() };
}

describe('Relay', () => {
  it('publishes claimed messages and marks them sent', async () => {
    const store = new FakeStore();
    store.pending = [msg('a'), msg('b')];
    const published: string[] = [];
    const relay = new Relay({ store, publisher: { publish: async (m) => { published.push(m.id); return { duplicate: false }; } }, logger: quiet });
    expect(await relay.runOnce()).toBe(2);
    expect(published).toEqual(['a', 'b']);
    expect(store.sent).toEqual(['a', 'b']);
  });

  it('does not mark a message sent when the broker did not confirm it', async () => {
    const store = new FakeStore();
    store.pending = [msg('a'), msg('b')];
    const relay = new Relay({
      store,
      publisher: { publish: async (m) => { if (m.id === 'a') throw new Error('broker down'); return { duplicate: false }; } },
      logger: quiet,
    });
    expect(await relay.runOnce()).toBe(1);
    expect(store.sent).toEqual(['b']); // 'a' stays leased and is retried after the lease expires
  });

  it('a duplicate ack still counts as delivered', async () => {
    const store = new FakeStore();
    store.pending = [msg('a')];
    const relay = new Relay({ store, publisher: { publish: async () => ({ duplicate: true }) }, logger: quiet });
    expect(await relay.runOnce()).toBe(1);
    expect(store.sent).toEqual(['a']);
  });

  it('start/stop: the loop drains pending messages and stops cleanly', async () => {
    const store = new FakeStore();
    store.pending = [msg('a')];
    const relay = new Relay({ store, publisher: { publish: async () => ({ duplicate: false }) }, idleMs: 10, logger: quiet });
    relay.start();
    await new Promise((r) => setTimeout(r, 50));
    await relay.stop();
    expect(store.sent).toEqual(['a']);
  });
});
