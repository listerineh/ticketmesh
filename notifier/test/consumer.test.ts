import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { headers as natsHeaders, type MsgHdrs } from '@nats-io/transport-node';
import { describe, expect, it } from 'vitest';
import { BACKOFF_MS, DURABLE, MAX_DELIVER, Processor, backoff, decide, handle, liveSubject, type ConsumedMsg } from '../src/consumer.js';
import { MemoryStore } from './fakes.js';

const contracts = fileURLToPath(new URL('../../contracts/events/', import.meta.url));
const paid = readFileSync(`${contracts}examples/orders.order.paid.v1.json`, 'utf8');
const quiet = { info: () => {}, warn: () => {}, error: () => {} };

class Live {
  sent: [string, string][] = [];
  publish(subject: string, data: string) {
    this.sent.push([subject, data]);
  }
}

function msg(body: string, delivered = 1, subject = 'orders.order.paid') {
  const h = natsHeaders();
  h.set('Nats-Msg-Id', 'm-1');
  h.set('traceparent', '00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01');
  const acts: unknown[] = [];
  const m: ConsumedMsg = {
    subject,
    data: new TextEncoder().encode(body),
    headers: h,
    info: { deliveryCount: delivered },
    ack: () => acts.push('ack'),
    nak: (ms) => acts.push(['nak', ms]),
    term: () => acts.push('term'),
  };
  return { m, acts };
}

class DLQ {
  published: [string, MsgHdrs][] = [];
  fail = false;
  async publish(subject: string, _data: Uint8Array, opts: { headers: MsgHdrs }) {
    if (this.fail) throw new Error('nats down');
    this.published.push([subject, opts.headers]);
  }
}

describe('processor', () => {
  it('records once and pushes live only the first time', async () => {
    const store = new MemoryStore();
    const live = new Live();
    const p = new Processor(store, live);
    expect(await p.process('orders.order.paid', paid)).toMatchObject({ outcome: 'ack', duplicate: false });
    expect(await p.process('orders.order.paid', paid)).toMatchObject({ outcome: 'ack', duplicate: true });
    expect(store.notifications.size).toBe(1);
    expect(live.sent.map(([s]) => s)).toEqual(['notifier.live.3f6e8a1c-2b4d-4e6f-8a0b-1c2d3e4f5a6b']);
  });

  it('a database failure is a retry with nothing pushed', async () => {
    const store = new MemoryStore();
    store.failWith = new Error('mongo down');
    const live = new Live();
    expect((await new Processor(store, live).process('orders.order.paid', paid)).outcome).toBe('retry');
    expect(live.sent).toEqual([]);
  });

  it('never builds a live subject from a buyer id NATS would split', () => {
    expect(liveSubject('u-1_A')).toBe('notifier.live.u-1_A');
    for (const bad of ['a.b', 'a*', '>', 'a b', '']) expect(liveSubject(bad)).toBeNull();
  });
});

describe('handle', () => {
  it('acks a new notification', async () => {
    const { m, acts } = msg(paid);
    expect(await handle(m, new Processor(new MemoryStore(), new Live()), new DLQ(), quiet)).toBe('ack');
    expect(acts).toEqual(['ack']);
  });

  it('naks transient failures with backoff', async () => {
    const store = new MemoryStore();
    store.failWith = new Error('mongo down');
    const { m, acts } = msg(paid, 2);
    expect(await handle(m, new Processor(store, new Live()), new DLQ(), quiet)).toBe('retry');
    expect(acts).toEqual([['nak', BACKOFF_MS[1]]]);
  });

  it('dead-letters poison and the last failed delivery, without the dedup header', async () => {
    for (const [body, delivered, failing] of [['not json', 1, false], [paid, MAX_DELIVER, true]] as const) {
      const store = new MemoryStore();
      if (failing) store.failWith = new Error('mongo down');
      const dlq = new DLQ();
      const { m, acts } = msg(body, delivered);
      expect(await handle(m, new Processor(store, new Live()), dlq, quiet)).toBe('poison');
      expect(acts).toEqual(['term']);
      const [[subject, h]] = dlq.published as [[string, MsgHdrs]];
      expect(subject).toBe(`dlq.${DURABLE}.orders.order.paid`);
      expect(h.has('Nats-Msg-Id')).toBe(false);
      expect(h.get('Ticketmesh-Original-Subject')).toBe('orders.order.paid');
      expect(h.get('traceparent')).toMatch(/^00-/);
    }
  });

  it('keeps the message when the DLQ is unreachable', async () => {
    const dlq = new DLQ();
    dlq.fail = true;
    const { m, acts } = msg('not json');
    expect(await handle(m, new Processor(new MemoryStore(), new Live()), dlq, quiet)).toBe('retry');
    expect(acts).toEqual([['nak', BACKOFF_MS[BACKOFF_MS.length - 1]]]);
  });

  it('decide and backoff', () => {
    expect(decide('retry', MAX_DELIVER - 1)).toBe('retry');
    expect(decide('retry', MAX_DELIVER)).toBe('poison');
    expect(decide('ack', MAX_DELIVER)).toBe('ack');
    expect([1, 2, 4, 9].map(backoff)).toEqual([BACKOFF_MS[0], BACKOFF_MS[1], BACKOFF_MS[3], BACKOFF_MS[3]]);
  });
});
