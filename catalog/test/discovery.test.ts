import { describe, expect, it } from 'vitest';
import { ListQuery, cityKey } from '../src/domain.js';
import { MemoryEventsRepo } from '../src/repo.js';
import { discoveryCases } from './discovery.cases.js';

describe('cityKey (keep in step with TicketStudio’s src/lib/discovery/city-key.ts)', () => {
  it.each([
    ['Quito', 'quito'],
    ['  quito ', 'quito'],
    ['QUITO', 'quito'],
    ['Bogotá', 'bogota'],
    ['São  Paulo', 'sao paulo'],
    ['Ciudad de\tMéxico', 'ciudad de mexico'],
    ['Zürich', 'zurich'],
    ['Łódź', 'łodz'],
  ])('%j is %j', (city, key) => expect(cityKey(city)).toBe(key));
});

describe('ListQuery (C12)', () => {
  it('takes a city and a from', () => {
    expect(ListQuery.parse({ city: ' Quito ', from: '2027-01-01T00:00:00Z' })).toMatchObject({ city: 'Quito', from: '2027-01-01T00:00:00Z', limit: 20 });
  });
  it.each([{ city: '' }, { city: 'x'.repeat(101) }, { from: 'tomorrow' }, { from: '2027-01-01' }])('refuses %j', (q) => {
    expect(ListQuery.safeParse(q).success).toBe(false);
  });
});

discoveryCases('MemoryEventsRepo', async () => new MemoryEventsRepo());
