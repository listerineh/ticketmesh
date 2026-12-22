import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { Ajv2020 } from 'ajv/dist/2020.js';
import addFormats from 'ajv-formats';
import { afterAll, beforeAll, describe, expect, it } from 'vitest';
import WebSocket from 'ws';
import { buildApp } from '../src/app.js';
import { EventHub, forwardAvailability } from '../src/event-hub.js';
import { Hub } from '../src/hub.js';
import { MemoryStore, notification } from './fakes.js';

// Producer side of the HTTP contract TicketStudio reads (contracts/http, slice g): the
// notifier's answers and the messages on both sockets validate against the committed schemas.
const contracts = fileURLToPath(new URL('../../contracts/', import.meta.url));
const ajv = new Ajv2020({ allErrors: true, strict: true });
addFormats.default(ajv);
const compiled = new Map<string, ReturnType<typeof ajv.compile>>();
function expectContract(name: string, body: unknown) {
  let validate = compiled.get(name);
  if (!validate) {
    validate = ajv.compile(JSON.parse(readFileSync(`${contracts}http/${name}.v1.schema.json`, 'utf8')));
    compiled.set(name, validate);
  }
  expect(validate(body), `${name}: ${JSON.stringify(validate.errors)}`).toBe(true);
}

const store = new MemoryStore();
const hub = new Hub(5);
const events = new EventHub({ perIp: 4, perInstance: 100 });
const { app } = buildApp({ store, hub, events, ticketTtlMs: 30_000, ping: async () => {} });
let base = '';
beforeAll(async () => {
  base = (await app.listen({ host: '127.0.0.1', port: 0 })).replace(/^http/, 'ws');
});
afterAll(() => app.close());
const buyer = { 'x-user-id': 'buyer-1' };

/** Opens a socket and resolves with the first `count` messages; `then` runs after the first. */
function hear(path: string, count: number, then: () => void): Promise<unknown[]> {
  return new Promise((resolve, reject) => {
    const heard: unknown[] = [];
    const ws = new WebSocket(base + path);
    ws.on('message', (d) => {
      heard.push(JSON.parse(d.toString()));
      if (heard.length === 1) then();
      if (heard.length === count) {
        ws.terminate();
        resolve(heard);
      }
    });
    ws.once('error', reject);
  });
}

const refunded = notification({
  id: 'c1111111-1111-4111-8111-111111111111',
  kind: 'refunded',
  refund: { cause: 'event_cancelled', message: 'The artist is ill.' },
});

describe('notifier answers keep the HTTP contract', () => {
  it('history, ws-ticket and the error body', async () => {
    await store.record(notification());
    const { paymentId: _, ...cancelled } = notification({ id: 'b1111111-1111-4111-8111-111111111111', kind: 'cancelled', reason: 'declined' });
    await store.record(cancelled);
    await store.record(refunded);
    const list = await app.inject({ url: '/v1/notifications', headers: buyer });
    expect(list.json<{ items: unknown[] }>().items).toHaveLength(3);
    expect(list.json<{ items: { id: string }[] }>().items.find((n) => n.id === refunded.id)).toMatchObject({ refund: refunded.refund });
    expectContract('notifications.list', list.json());
    expectContract('notifications.ws-ticket', (await app.inject({ method: 'POST', url: '/v1/notifications/ws-ticket', headers: buyer })).json());
    expectContract('error', (await app.inject({ url: '/v1/notifications' })).json());
  });

  it("the order socket: ready, then the buyer's notifications", async () => {
    const { ticket } = (await app.inject({ method: 'POST', url: '/v1/notifications/ws-ticket', headers: buyer })).json<{ ticket: string }>();
    const heard = await hear(`/v1/notifications/ws?ticket=${ticket}`, 3, () => {
      hub.push(notification());
      hub.push(refunded);
    });
    expect(heard[2]).toMatchObject({ notification: { kind: 'refunded', refund: refunded.refund } });
    for (const m of heard) expectContract('notifications.order-channel-message', m);
  });

  it('the event channel: ready, then the changes inventory publishes', async () => {
    const example = readFileSync(`${contracts}events/examples/inventory.availability.changed.v1.json`, 'utf8');
    const { data } = JSON.parse(example) as { data: { eventId: string } };
    const heard = await hear(`/v1/notifications/events/${data.eventId}/ws`, 2, () => forwardAvailability(events, example));
    expect(heard[1]).toMatchObject({ type: 'availability' });
    for (const m of heard) expectContract('notifications.event-channel-message', m);
  });
});
