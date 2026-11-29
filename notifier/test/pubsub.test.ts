import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { describe, expect, it } from 'vitest';
import { buildApp } from '../src/app.js';
import { loadConfig } from '../src/config.js';
import { Processor, type LivePublisher } from '../src/consumer.js';
import type { Notification } from '../src/events.js';
import { Hub } from '../src/hub.js';
import { BadPushError, parsePush, registerPush } from '../src/pubsub.js';
import { MemoryStore } from './fakes.js';

const contracts = fileURLToPath(new URL('../../contracts/events/', import.meta.url));
const paid = readFileSync(`${contracts}examples/orders.order.paid.v1.json`, 'utf8');
const GOOGLE = { 'x-user-id': 'google:pubsub-push@p.iam.gserviceaccount.com', 'content-type': 'application/json' };

function envelope(data: string, subject = 'orders.order.paid', attempt?: number) {
  return {
    message: { data: Buffer.from(data).toString('base64'), attributes: { subject, traceparent: '00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01' }, messageId: '42' },
    subscription: 'projects/p/subscriptions/notifier',
    ...(attempt ? { deliveryAttempt: attempt } : {}),
  };
}

function setup() {
  const store = new MemoryStore();
  const pushed: Notification[] = [];
  const hub = new Hub(5);
  const live: LivePublisher = { publish: (_s, data) => void pushed.push(JSON.parse(data) as Notification) };
  const { app } = buildApp({ store, hub, ticketTtlMs: 30_000, ping: async () => {} });
  registerPush(app, (subject, body) => new Processor(store, live).process(subject, body));
  return { app, store, pushed };
}

describe('Pub/Sub push', () => {
  it('parses the envelope', () => {
    const p = parsePush(envelope(paid, 'orders.order.paid', 3));
    expect(p.subject).toBe('orders.order.paid');
    expect(JSON.parse(p.data).type).toBe('ticketmesh.orders.order.paid.v1');
    expect(p.attempt).toBe(3);
    expect(parsePush(envelope(paid)).attempt).toBe(1);
    for (const bad of [{}, { message: {} }, { message: { data: '!!', attributes: { subject: 'x' } } }, { message: { data: '', attributes: {} } }]) {
      expect(() => parsePush(bad)).toThrow(BadPushError);
    }
  });

  it('records once, pushes live once, acks every delivery', async () => {
    const { app, store, pushed } = setup();
    for (let i = 0; i < 3; i++) {
      const r = await app.inject({ method: 'POST', url: '/internal/pubsub/notifier', headers: GOOGLE, payload: envelope(paid) });
      expect(r.statusCode).toBe(204);
    }
    expect(store.notifications.size).toBe(1);
    expect(pushed.map((n) => n.kind)).toEqual(['paid']);
    await app.close();
  });

  it('poison is 422 and a database failure is 503', async () => {
    const { app, store } = setup();
    const poison = await app.inject({ method: 'POST', url: '/internal/pubsub/notifier', headers: GOOGLE, payload: envelope('{"not":"an event"}') });
    expect(poison.statusCode).toBe(422);
    const bad = await app.inject({ method: 'POST', url: '/internal/pubsub/notifier', headers: GOOGLE, payload: { nope: 1 } });
    expect(bad.statusCode).toBe(422);
    store.failWith = new Error('mongo down');
    const down = await app.inject({ method: 'POST', url: '/internal/pubsub/notifier', headers: GOOGLE, payload: envelope(paid) });
    expect(down.statusCode).toBe(503);
    await app.close();
  });

  it('is for Google only', async () => {
    const { app, store } = setup();
    for (const headers of [{}, { 'x-user-id': 'buyer-1' }]) {
      const r = await app.inject({ method: 'POST', url: '/internal/pubsub/notifier', headers, payload: envelope(paid) });
      expect(r.statusCode).toBe(401);
    }
    expect(store.notifications.size).toBe(0);
    await app.close();
  });

  it('config: NATS_URL is needed only on the NATS bus', () => {
    const base = { MONGO_URL: 'mongodb://m:27017' };
    expect(() => loadConfig(base)).toThrow(/NATS_URL/);
    expect(loadConfig({ ...base, NOTIFIER_BUS: 'pubsub' }).NOTIFIER_BUS).toBe('pubsub');
  });
});
