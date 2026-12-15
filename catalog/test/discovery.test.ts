import { describe, expect, it } from 'vitest';
import { ListQuery, NEAR, type NearEvent, NearQuery, cityKey, metresBetween, nearPage } from '../src/domain.js';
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

describe('NearQuery (C14)', () => {
  it('takes a point, with a 25 km radius and offset 0 by default', () => {
    expect(NearQuery.parse({ lat: '-0.21', lng: '-78.49' })).toEqual({ lat: -0.21, lng: -78.49, radiusKm: 25, offset: 0 });
    expect(NearQuery.parse({ lat: '0', lng: '0', radiusKm: '100', offset: '99' })).toMatchObject({ radiusKm: 100, offset: 99 });
  });
  it.each([
    {},
    { lat: '0' },
    { lat: '91', lng: '0' },
    { lat: '0', lng: '-181' },
    { lat: 'north', lng: '0' },
    { lat: '0', lng: '0', radiusKm: '0' },
    { lat: '0', lng: '0', radiusKm: '101' },
    { lat: '0', lng: '0', offset: '100' },
    { lat: '0', lng: '0', offset: '2.5' },
    { lat: '0', lng: '0', limit: '5' },
  ])('refuses %j', (q) => {
    expect(NearQuery.safeParse(q).success).toBe(false);
  });
});

describe('metresBetween and nearPage (C14)', () => {
  it('measures on $geoNear’s sphere of 6,378,100 m', () => {
    expect(metresBetween({ lat: 0, lng: 0 }, { lat: 0, lng: 0 })).toBe(0);
    expect(metresBetween({ lat: 0, lng: 0 }, { lat: 1, lng: 0 })).toBe(111_319);
  });
  it('cuts pages of 20, with no next offset on the last of the 100 nearest', () => {
    const nearest = Array.from({ length: NEAR.results }, (_, i) => ({ id: String(i), distanceMetres: i }) as unknown as NearEvent);
    expect(nearPage(nearest, 0)).toMatchObject({ nextOffset: 20 });
    expect(nearPage(nearest, 80).items).toHaveLength(20);
    expect(nearPage(nearest, 80)).not.toHaveProperty('nextOffset');
    expect(nearPage(nearest.slice(0, 20), 0)).not.toHaveProperty('nextOffset');
    expect(nearPage([], 0)).toEqual({ items: [] });
  });
});

discoveryCases('MemoryEventsRepo', async () => new MemoryEventsRepo());
