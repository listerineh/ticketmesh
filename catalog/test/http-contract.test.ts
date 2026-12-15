import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { Ajv2020 } from 'ajv/dist/2020.js';
import addFormats from 'ajv-formats';
import { afterAll, describe, expect, it } from 'vitest';
import { buildApp } from '../src/app.js';
import { MemoryEventsRepo } from '../src/repo.js';
import { MemoryVenuesRepo } from '../src/venues.js';
import { eventInput, eventInputV2, venueInput } from './fixtures.js';

// Producer side of the HTTP contract TicketStudio reads (contracts/http, slice g): every answer
// the catalog gives on the routes TicketStudio calls validates against the committed schema.
const contracts = fileURLToPath(new URL('../../contracts/http/', import.meta.url));
const ajv = new Ajv2020({ allErrors: true, strict: true });
addFormats.default(ajv);
const compiled = new Map<string, ReturnType<typeof ajv.compile>>();
function expectContract(name: string, body: unknown) {
  let validate = compiled.get(name);
  if (!validate) {
    validate = ajv.compile(JSON.parse(readFileSync(`${contracts}${/\.v\d+$/.test(name) ? name : `${name}.v1`}.schema.json`, 'utf8')));
    compiled.set(name, validate);
  }
  expect(validate(body), `${name}: ${JSON.stringify(validate.errors)}`).toBe(true);
}

const org = { 'x-user-id': 'org-1', 'x-business-id': 'biz-1' };
const { app } = buildApp({ repo: new MemoryEventsRepo(), venues: new MemoryVenuesRepo(), ping: async () => {} });
afterAll(() => app.close());

describe('catalog answers keep the HTTP contract', () => {
  it('create, publish, read by id and by slug, list: catalog.event and catalog.event-page', async () => {
    // The last one has its venue's pin (C15): the event and the city list carry it.
    const pinned = eventInput({ slug: 'pinned-quito', venue: { name: 'Coliseo', city: 'Quito', coordinates: { lat: -0.21289, lng: -78.49428 } } });
    for (const input of [eventInput(), eventInputV2(), pinned]) {
      const created = await app.inject({ method: 'POST', url: '/v1/events', headers: org, payload: input });
      expect(created.statusCode).toBe(201);
      expectContract('catalog.event-draft', created.json());
      const { id } = created.json() as { id: string };
      const published = await app.inject({ method: 'POST', url: `/v1/events/${id}/publish`, headers: org });
      expect(published.statusCode).toBe(200);
      expectContract('catalog.event', published.json());
      expectContract('catalog.event', (await app.inject({ url: `/v1/events/${id}` })).json());
      expectContract('catalog.event', (await app.inject({ url: `/v1/events/slug/${input.slug}` })).json());
    }
    const page = await app.inject({ url: '/v1/events?status=published&limit=1' });
    expectContract('catalog.event-page', page.json());
    expect((page.json() as { nextCursor: unknown }).nextCursor).not.toBeNull();
  });

  it('one city and the cities on sale: catalog.event-page and catalog.city-list (C12, C13)', async () => {
    expectContract('catalog.event-page', (await app.inject({ url: '/v1/events?status=published&city=QUITO' })).json());
    const cities = await app.inject({ url: '/v1/events/cities' });
    expect(cities.statusCode).toBe(200);
    expect((cities.json() as { items: unknown[] }).items.length).toBeGreaterThan(0);
    expect((cities.json() as { items: { key: string; center?: unknown }[] }).items.find((c) => c.key === 'quito')?.center).toEqual({
      lat: -0.21289,
      lng: -78.49428,
    });
    expectContract('catalog.city-list', cities.json());
    expectContract('error', (await app.inject({ url: '/v1/events?from=tomorrow' })).json());
  });

  it('events near a point: catalog.event-near-page (C14)', async () => {
    const near = await app.inject({ url: '/v1/events/near?lat=-0.21&lng=-78.49' });
    expect(near.statusCode).toBe(200);
    const body = near.json() as { items: Array<{ slug: string; distanceMetres: number }> };
    expect(body.items.map((e) => e.slug)).toEqual(['pinned-quito']);
    expectContract('catalog.event-near-page', body);
    const bad = await app.inject({ url: '/v1/events/near?lat=91&lng=0' });
    expect(bad.statusCode).toBe(400);
    expectContract('error', bad.json());
  });

  it('my business’s events: catalog.business-event-page v2 (C11)', async () => {
    await app.inject({ method: 'POST', url: '/v1/events', headers: org, payload: eventInput({ slug: 'a-draft-for-c11' }) });
    const page = await app.inject({ url: '/v1/business/events?limit=1', headers: org });
    expect(page.statusCode).toBe(200);
    expectContract('catalog.business-event-page.v2', page.json());
    expect((page.json() as { items: Array<{ status: string }> }).items[0]?.status).toBe('draft');
  });

  it('drafts: catalog.event-draft, the conflicts and error.event-incomplete (C11, slice d)', async () => {
    const created = await app.inject({
      method: 'POST',
      url: '/v1/events',
      headers: org,
      payload: { slug: 'contract-draft-a1b2', name: 'Contract draft', startsAt: '2027-02-14T01:00:00Z', currency: 'USD' },
    });
    expect(created.statusCode).toBe(201);
    expectContract('catalog.event-draft', created.json());
    const { id } = created.json() as { id: string };
    expectContract('catalog.event-draft', (await app.inject({ url: `/v1/business/events/${id}`, headers: org })).json());
    const unpriced = { blocks: [{ kind: 'standing', id: 'pista', name: 'Pista', capacity: 50 }] };
    const patched = await app.inject({
      method: 'PATCH',
      url: `/v1/events/${id}`,
      headers: org,
      payload: { version: 1, description: 'Two bands.', venue: { name: 'Hall', city: 'Quito' }, seatMap: unpriced },
    });
    expect(patched.statusCode).toBe(200);
    expectContract('catalog.event-draft', patched.json());
    expectContract('catalog.business-event-page.v2', (await app.inject({ url: '/v1/business/events', headers: org })).json());
    const stale = await app.inject({ method: 'PATCH', url: `/v1/events/${id}`, headers: org, payload: { version: 1 } });
    expect(stale.statusCode).toBe(409);
    expectContract('error', stale.json());
    const incomplete = await app.inject({ method: 'POST', url: `/v1/events/${id}/publish`, headers: org });
    expect(incomplete.statusCode).toBe(422);
    expectContract('error', incomplete.json());
    expectContract('error.event-incomplete', (incomplete.json() as { error: { details: unknown } }).error.details);
  });

  it('the venue library: catalog.venue and catalog.venue-page (C10)', async () => {
    const created = await app.inject({ method: 'POST', url: '/v1/business/venues', headers: org, payload: venueInput() });
    expect(created.statusCode).toBe(201);
    expectContract('catalog.venue', created.json());
    const { id } = created.json() as { id: string };
    expectContract('catalog.venue', (await app.inject({ url: `/v1/business/venues/${id}`, headers: org })).json());
    const saved = await app.inject({ method: 'PUT', url: `/v1/business/venues/${id}`, headers: org, payload: { ...venueInput(), version: 1 } });
    expect(saved.statusCode).toBe(200);
    expectContract('catalog.venue', saved.json());
    expectContract('catalog.venue-page', (await app.inject({ url: '/v1/business/venues', headers: org })).json());
    const stale = await app.inject({ method: 'PUT', url: `/v1/business/venues/${id}`, headers: org, payload: { ...venueInput(), version: 1 } });
    expect(stale.statusCode).toBe(409);
    expectContract('error', stale.json());
  });

  it('errors: the error body', async () => {
    for (const res of [
      await app.inject({ method: 'POST', url: '/v1/events', payload: eventInput() }),
      await app.inject({ method: 'POST', url: '/v1/events', headers: org, payload: { ...eventInput(), currency: 'usd' } }),
      await app.inject({ url: '/v1/events/slug/no-such-event' }),
      await app.inject({ url: '/v1/events/00000000-0000-4000-8000-000000000000' }),
      await app.inject({ url: '/v1/business/events?cursor=nope', headers: org }),
      await app.inject({ url: '/v1/business/events', headers: { 'x-user-id': 'buyer-1' } }),
    ]) {
      expect(res.statusCode).toBeGreaterThanOrEqual(400);
      expectContract('error', res.json());
    }
  });
});
