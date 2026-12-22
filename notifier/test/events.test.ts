import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { Ajv2020 } from 'ajv/dist/2020.js';
import addFormats from 'ajv-formats';
import { describe, expect, it } from 'vitest';
import { OUTCOME_SUBJECTS, PoisonMessageError, parseAvailabilityChanged, parseOutcome } from '../src/events.js';

// Consumer side of the contract: the shared examples orders' contract test
// also checks must parse here, and what we accept must match the schema.
const contracts = fileURLToPath(new URL('../../contracts/events/', import.meta.url));
const load = (p: string) => JSON.parse(readFileSync(`${contracts}${p}`, 'utf8')) as Record<string, unknown>;
const ajv = new Ajv2020({ allErrors: true, strict: true });
addFormats.default(ajv);

describe('order outcome contracts', () => {
  for (const subject of OUTCOME_SUBJECTS) {
    it(`parses the shared ${subject} example`, () => {
      const example = load(`examples/${subject}.v1.json`);
      expect(ajv.validate(load(`${subject}.v1.schema.json`), example)).toBe(true);
      const n = parseOutcome(subject, JSON.stringify(example));
      expect(n.kind).toBe(subject.split('.')[2]);
      expect(n.buyerId).toBe('3f6e8a1c-2b4d-4e6f-8a0b-1c2d3e4f5a6b');
      expect(n.id).toBe(example.id);
    });
  }

  it('keeps what each kind adds', () => {
    expect(parseOutcome('orders.order.cancelled', JSON.stringify(load('examples/orders.order.cancelled.v1.json'))).reason).toBe('declined');
    expect(parseOutcome('orders.order.paid', JSON.stringify(load('examples/orders.order.paid.v1.json'))).paymentId).toBeDefined();
  });

  it('says why the money came back (C25), and still reads a refund that does not', () => {
    const subject = 'orders.order.refunded';
    const ev = load(`examples/${subject}.v1.json`);
    const data = ev.data as Record<string, unknown>;
    const schema = load(`${subject}.v1.schema.json`);
    const validate = ajv.getSchema(String(schema.$id)) ?? ajv.compile(schema);
    const read = () => parseOutcome(subject, JSON.stringify(ev));
    expect(read().refund).toEqual(data.refund);

    data.refund = { cause: 'hold_lapsed', message: null };
    expect(validate(ev), JSON.stringify(validate.errors)).toBe(true);
    expect(read().refund).toEqual({ cause: 'hold_lapsed', message: null });

    delete data.refund; // as orders sent it before c4
    expect(validate(ev)).toBe(true);
    expect(read()).not.toHaveProperty('refund');

    for (const refund of [{ cause: 'bored', message: null }, { cause: 'event_cancelled' }, { cause: 'event_cancelled', message: '' }, { cause: 'event_cancelled', message: 'x'.repeat(501) }]) {
      data.refund = refund;
      expect(validate(ev), JSON.stringify(refund)).toBe(false);
      expect(read).toThrow(PoisonMessageError);
    }
  });

  it('ignores fields it does not know (tolerant reader)', () => {
    const ev = load('examples/orders.order.paid.v1.json');
    (ev.data as Record<string, unknown>).loyaltyPoints = 7;
    expect(parseOutcome('orders.order.paid', JSON.stringify(ev)).orderId).toBeDefined();
  });

  it('accepts an order of places only (phase 12): no seats, zones in the schema', () => {
    const ev = load('examples/orders.order.paid.v1.json');
    const data = ev.data as Record<string, unknown>;
    data.seatIds = [];
    data.zones = [{ zoneId: 'pista', quantity: 3, priceCents: 1500 }];
    const schema = load('orders.order.paid.v1.schema.json');
    const validate = ajv.getSchema(String(schema.$id)) ?? ajv.compile(schema);
    expect(validate(ev)).toBe(true);
    expect(parseOutcome('orders.order.paid', JSON.stringify(ev)).seatIds).toEqual([]);
  });

  const bad: [string, (e: Record<string, unknown>) => void][] = [
    ['lowercase currency', (e) => ((e.data as Record<string, unknown>).currency = 'usd')],
    ['missing buyer', (e) => delete (e.data as Record<string, unknown>).buyerId],
    ['a v2 type', (e) => (e.type = 'ticketmesh.orders.order.paid.v2')],
    ['a type that does not match the subject', (e) => (e.type = 'ticketmesh.orders.order.expired.v1')],
  ];
  for (const [name, mutate] of bad) {
    it(`rejects ${name} as poison`, () => {
      const ev = load('examples/orders.order.paid.v1.json');
      mutate(ev);
      expect(() => parseOutcome('orders.order.paid', JSON.stringify(ev))).toThrow(PoisonMessageError);
    });
  }

  it('rejects other subjects and non-JSON', () => {
    expect(() => parseOutcome('orders.order.placed', '{}')).toThrow(PoisonMessageError);
    expect(() => parseOutcome('orders.order.paid', 'not json')).toThrow(PoisonMessageError);
  });
});

describe('availability change contract', () => {
  it('parses the shared example, which satisfies the schema', () => {
    const example = load('examples/inventory.availability.changed.v1.json');
    expect(ajv.validate(load('inventory.availability.changed.v1.schema.json'), example)).toBe(true);
    expect(parseAvailabilityChanged(JSON.stringify(example))).toEqual((example as { data: unknown }).data);
  });

  it('refuses what a page could not apply', () => {
    const example = load('examples/inventory.availability.changed.v1.json') as { data: Record<string, unknown> };
    for (const data of [
      { ...example.data, seq: 0 },
      { ...example.data, seats: { 'platea-A-1': 'gone' } },
      { ...example.data, zones: { pista: { available: -1 } } },
      { ...example.data, eventId: 'nope' },
    ]) {
      expect(() => parseAvailabilityChanged(JSON.stringify({ ...example, data }))).toThrow(PoisonMessageError);
    }
    expect(() => parseAvailabilityChanged('not json')).toThrow(PoisonMessageError);
  });
});
