import { describe, expect, it } from 'vitest';
import { EventCreate, capacityOf } from '../src/domain.js';
import { decodeCursor, encodeCursor } from '../src/repo.js';
import { InvalidCursorError } from '../src/domain.js';
import { eventInput } from './fixtures.js';

describe('EventCreate', () => {
  it('accepts a valid event', () => {
    expect(EventCreate.safeParse(eventInput()).success).toBe(true);
  });

  const invalid: Array<[string, unknown]> = [
    ['slug not kebab-case', { slug: 'Nebula Live' }],
    ['datetime without offset', { startsAt: '2027-03-14T20:00:00' }],
    ['lowercase currency', { currency: 'usd' }],
    ['no sections', { seatMap: { sections: [] } }],
    ['row with zero seats', { seatMap: { sections: [{ id: 'a', name: 'A', priceCents: 1, rows: [{ label: 'A', seats: 0 }] }] } }],
    ['duplicate section id', { seatMap: { sections: [
      { id: 'a', name: 'A', priceCents: 1, rows: [{ label: 'A', seats: 1 }] },
      { id: 'a', name: 'B', priceCents: 1, rows: [{ label: 'A', seats: 1 }] },
    ] } }],
    ['duplicate row label', { seatMap: { sections: [{ id: 'a', name: 'A', priceCents: 1, rows: [{ label: 'A', seats: 1 }, { label: 'A', seats: 2 }] }] } }],
    ['unknown field (strict)', { status: 'published' }],
  ];
  it.each(invalid)('rejects %s', (_name, patch) => {
    expect(EventCreate.safeParse({ ...eventInput(), ...(patch as object) }).success).toBe(false);
  });
});

describe('capacityOf', () => {
  it('sums seats across rows and sections', () => {
    expect(capacityOf(eventInput().seatMap)).toBe(30);
  });
});

describe('cursor', () => {
  it('round-trips', () => {
    const c = encodeCursor({ startsAt: '2027-03-15T01:00:00.000Z', id: 'abc' });
    expect(decodeCursor(c)).toEqual({ s: '2027-03-15T01:00:00.000Z', i: 'abc' });
  });

  it.each(['not-base64-json', Buffer.from('{"s":1}').toString('base64url'), Buffer.from('{"s":"x","i":"y"}').toString('base64url')])(
    'rejects %s',
    (raw) => {
      expect(() => decodeCursor(raw)).toThrow(InvalidCursorError);
    },
  );
});
