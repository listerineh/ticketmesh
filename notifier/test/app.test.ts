import { afterEach, describe, expect, it, vi } from 'vitest';
import WebSocket from 'ws';
import { buildApp } from '../src/app.js';
import { EventHub } from '../src/event-hub.js';
import { Hub } from '../src/hub.js';
import { MemoryStore, notification } from './fakes.js';

function setup(maxPerBuyer = 5, channels = true) {
  const events = channels ? new EventHub({ perIp: 2, perInstance: 100 }) : undefined;
  const store = new MemoryStore();
  const hub = new Hub(maxPerBuyer);
  const { app, startDraining } = buildApp({ store, hub, events, ticketTtlMs: 30_000, ping: async () => {} });
  return { app, store, hub, events, startDraining };
}

async function ticketFor(app: ReturnType<typeof setup>['app'], buyer: string): Promise<string> {
  const r = await app.inject({ method: 'POST', url: '/v1/notifications/ws-ticket', headers: { 'x-user-id': buyer } });
  expect(r.statusCode).toBe(201);
  expect(r.headers['cache-control']).toBe('no-store');
  return r.json<{ ticket: string }>().ticket;
}

let open: { close(): Promise<void> }[] = [];
afterEach(async () => {
  await Promise.all(open.map((a) => a.close()));
  open = [];
});

describe('notifier HTTP API', () => {
  it('tickets and history need the identity the sidecar sets', async () => {
    const { app } = setup();
    open.push(app);
    for (const [method, url] of [['POST', '/v1/notifications/ws-ticket'], ['GET', '/v1/notifications']] as const) {
      const r = await app.inject({ method, url, headers: { 'x-request-id': 'req-12345678' } });
      expect(r.statusCode).toBe(401);
      expect(r.json()).toMatchObject({ error: { code: 'unauthorized', request_id: 'req-12345678' } });
    }
  });

  it('history is per buyer, newest first', async () => {
    const { app, store } = setup();
    open.push(app);
    await store.record(notification({ id: 'a1111111-1111-4111-8111-111111111111', at: '2027-01-01T00:00:00Z' }));
    await store.record(notification({ id: 'b1111111-1111-4111-8111-111111111111', at: '2027-01-02T00:00:00Z' }));
    await store.record(notification({ id: 'c1111111-1111-4111-8111-111111111111', buyerId: 'someone-else' }));
    const r = await app.inject({ method: 'GET', url: '/v1/notifications', headers: { 'x-user-id': 'buyer-1' } });
    expect(r.json<{ items: { id: string }[] }>().items.map((i) => i.id[0])).toEqual(['b', 'a']);
  });
});

// Real sockets on loopback, not app.injectWS: @fastify/websocket 11.3.7's
// injectWS sends Sec-WebSocket-Version as a number, which ws 8.23 rejects
// with 400. Browsers send strings, so a real client is the faithful test.
async function listen(app: ReturnType<typeof setup>['app']): Promise<string> {
  const url = await app.listen({ host: '127.0.0.1', port: 0 });
  return url.replace(/^http/, 'ws');
}

/** A test client that queues messages from the first byte: the server sends
 * "ready" right after the upgrade, before an awaiting test could listen. */
class Client {
  private readonly queue: Record<string, unknown>[] = [];
  private waiter: ((m: Record<string, unknown>) => void) | undefined;
  readonly closed: Promise<number>;

  constructor(readonly ws: WebSocket) {
    ws.on('message', (d) => {
      const m = JSON.parse(d.toString()) as Record<string, unknown>;
      if (this.waiter) {
        this.waiter(m);
        this.waiter = undefined;
      } else this.queue.push(m);
    });
    this.closed = new Promise((resolve) => ws.once('close', (code) => resolve(code)));
  }

  next(): Promise<Record<string, unknown>> {
    const m = this.queue.shift();
    if (m) return Promise.resolve(m);
    return new Promise((resolve) => (this.waiter = resolve));
  }
}

function connect(base: string, path: string, headers: Record<string, string> = {}): Promise<Client> {
  return new Promise((resolve, reject) => {
    const ws = new WebSocket(base + path, { headers });
    const client = new Client(ws);
    ws.once('open', () => resolve(client));
    ws.once('unexpected-response', (_req, res) => reject(new Error(`refused with ${res.statusCode}`)));
    ws.once('error', reject);
  });
}

describe('notifier WebSocket', () => {
  it("a valid ticket opens a socket that receives the buyer's notifications", async () => {
    const { app, hub } = setup();
    open.push(app);
    const base = await listen(app);
    const ws = await connect(base, `/v1/notifications/ws?ticket=${await ticketFor(app, 'buyer-1')}`);
    expect(await ws.next()).toEqual({ type: 'ready' });

    expect(hub.push(notification({ buyerId: 'someone-else' }))).toBe(0);
    expect(hub.push(notification())).toBe(1);
    expect(await ws.next()).toMatchObject({ type: 'notification', notification: { kind: 'paid', buyerId: 'buyer-1' } });
    ws.ws.terminate();
  });

  it('a ticket works once', async () => {
    const { app } = setup();
    open.push(app);
    const base = await listen(app);
    const ticket = await ticketFor(app, 'buyer-1');
    const ws = await connect(base, `/v1/notifications/ws?ticket=${ticket}`);
    await ws.next();
    await expect(connect(base, `/v1/notifications/ws?ticket=${ticket}`)).rejects.toThrow(/401/);
    ws.ws.terminate();
  });

  it('missing, malformed or expired tickets are refused before the upgrade', async () => {
    const { app, store } = setup();
    open.push(app);
    const base = await listen(app);
    const expired = await store.issueTicket('buyer-1', 1_000, new Date(Date.now() - 60_000));
    for (const path of ['/v1/notifications/ws', '/v1/notifications/ws?ticket=short', `/v1/notifications/ws?ticket=${expired}`]) {
      await expect(connect(base, path)).rejects.toThrow(/401/);
    }
  });

  it('caps sockets per buyer', async () => {
    const { app } = setup(1);
    open.push(app);
    const base = await listen(app);
    const first = await connect(base, `/v1/notifications/ws?ticket=${await ticketFor(app, 'buyer-1')}`);
    await first.next();
    const second = await connect(base, `/v1/notifications/ws?ticket=${await ticketFor(app, 'buyer-1')}`);
    expect(await second.closed).toBe(1008);
    first.ws.terminate();
  });

  it('shutdown closes sockets with 1001 so clients reconnect elsewhere', async () => {
    const { app, hub } = setup();
    open.push(app);
    const base = await listen(app);
    const ws = await connect(base, `/v1/notifications/ws?ticket=${await ticketFor(app, 'buyer-1')}`);
    await ws.next();
    hub.closeAll();
    expect(await ws.closed).toBe(1001);
  });

  it('readiness fails while draining', async () => {
    const { app, startDraining } = setup();
    open.push(app);
    expect((await app.inject('/readyz')).statusCode).toBe(200);
    startDraining();
    expect((await app.inject('/readyz')).statusCode).toBe(503);
  });
});

const EVENT = 'e0000000-0000-4000-8000-000000000002';
const channel = (id = EVENT) => `/v1/notifications/events/${id}/ws`;

describe("an event's public channel", () => {
  it('needs no ticket: ready, then the changes to that event only', async () => {
    const { app, events } = setup();
    open.push(app);
    const base = await listen(app);
    const ws = await connect(base, channel());
    expect(await ws.next()).toEqual({ type: 'ready' });
    const change = { eventId: EVENT, seq: 7, seats: { 'platea-A-1': 'held' }, zones: {} };
    expect(events!.push('e0000000-0000-4000-8000-000000000003', { type: 'availability', availability: change })).toBe(0);
    expect(events!.push(EVENT, { type: 'availability', availability: change })).toBe(1);
    expect(await ws.next()).toEqual({ type: 'availability', availability: change });
    ws.ws.terminate();
  });

  it('refuses a client past its sockets on the event with 429, before the upgrade', async () => {
    const { app, events } = setup();
    open.push(app);
    const base = await listen(app);
    const me = { 'x-client-ip': '203.0.113.7' };
    const tabs = [await connect(base, channel(), me), await connect(base, channel(), me)];
    await expect(connect(base, channel(), me)).rejects.toThrow(/429/);
    // Another client, and the same client on another event, still get in.
    const other = await connect(base, channel(), { 'x-client-ip': '203.0.113.8' });
    const elsewhere = await connect(base, channel('e0000000-0000-4000-8000-000000000003'), me);
    expect(events!.connections).toBe(4);
    tabs[0]!.ws.close();
    await tabs[0]!.closed;
    await vi.waitFor(() => expect(events!.connections).toBe(3));
    const again = await connect(base, channel(), me);
    for (const c of [tabs[1]!, other, elsewhere, again]) c.ws.terminate();
  });

  it('refuses what is not an event id, and answers 404 where channels are off', async () => {
    const on = setup();
    const off = setup(5, false);
    open.push(on.app, off.app);
    await expect(connect(await listen(on.app), '/v1/notifications/events/nope/ws')).rejects.toThrow(/400/);
    await expect(connect(await listen(off.app), channel())).rejects.toThrow(/404/);
  });

  it('refuses new channels while draining', async () => {
    const { app, startDraining } = setup();
    open.push(app);
    const base = await listen(app);
    startDraining();
    await expect(connect(base, channel())).rejects.toThrow(/503/);
  });
});

describe('error envelope', () => {
  it("keeps Fastify's own 4xx instead of turning them into 500", async () => {
    const { app } = setup();
    open.push(app);
    const r = await app.inject({ method: 'POST', url: '/v1/notifications/ws-ticket', headers: { 'x-user-id': 'b', 'content-type': 'application/json' }, payload: 'x'.repeat(4096) });
    expect(r.statusCode).toBe(413);
    expect(r.json()).toMatchObject({ error: { code: 'fst_err_ctp_body_too_large' } });
  });
});
