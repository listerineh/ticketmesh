import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import { buildApp, type App } from '../src/app.js';
import { MemoryEventsRepo, type EventsRepo } from '../src/repo.js';
import { eventInput } from './fixtures.js';

const org = { 'x-user-id': 'org-1', 'x-business-id': 'biz-1' };
let ctx: App;
let ready: boolean;

function setup(repo: EventsRepo = new MemoryEventsRepo()) {
  ready = true;
  ctx = buildApp({ repo, ping: async () => { if (!ready) throw new Error('down'); } });
}

beforeEach(() => setup());
afterEach(async () => { await ctx.app.close(); });

describe('POST /v1/events', () => {
  it('creates a draft event with computed capacity', async () => {
    const res = await ctx.app.inject({ method: 'POST', url: '/v1/events', headers: org, payload: eventInput() });
    expect(res.statusCode).toBe(201);
    const body = res.json();
    expect(body).toMatchObject({ slug: 'nebula-live-quito', status: 'draft', capacity: 30, createdBy: 'org-1', startsAt: '2027-03-15T01:00:00.000Z' });
    expect(res.headers.location).toBe(`/v1/events/${body.id}`);
  });

  it('returns 401 without the identity the sidecar sets', async () => {
    const res = await ctx.app.inject({ method: 'POST', url: '/v1/events', payload: eventInput() });
    expect(res.statusCode).toBe(401);
    expect(res.json().error.code).toBe('unauthorized');
  });

  it('returns 400 with field paths for invalid input', async () => {
    const res = await ctx.app.inject({ method: 'POST', url: '/v1/events', headers: org, payload: { ...eventInput(), currency: 'usd' } });
    expect(res.statusCode).toBe(400);
    expect(res.json().error).toMatchObject({ code: 'validation_failed', details: [{ path: 'currency' }] });
  });

  it('returns 409 on duplicate slug', async () => {
    await ctx.app.inject({ method: 'POST', url: '/v1/events', headers: org, payload: eventInput() });
    const res = await ctx.app.inject({ method: 'POST', url: '/v1/events', headers: org, payload: eventInput() });
    expect(res.statusCode).toBe(409);
    expect(res.json().error.code).toBe('conflict');
  });

  it('returns 400 on malformed JSON', async () => {
    const res = await ctx.app.inject({ method: 'POST', url: '/v1/events', headers: { ...org, 'content-type': 'application/json' }, payload: '{nope' });
    expect(res.statusCode).toBe(400);
  });
});

describe('GET /v1/events', () => {
  it('paginates with a keyset cursor and no duplicates', async () => {
    for (let d = 1; d <= 5; d++) {
      const created = await ctx.app.inject({ method: 'POST', url: '/v1/events', headers: org, payload: eventInput({ slug: `show-${d}`, startsAt: `2027-01-0${d}T20:00:00Z` }) });
      // The public list shows published events only.
      await ctx.app.inject({ method: 'POST', url: `/v1/events/${created.json().id}/publish`, headers: org });
    }
    const seen: string[] = [];
    let cursor: string | null = null;
    do {
      const url: string = `/v1/events?limit=2${cursor ? `&cursor=${cursor}` : ''}`;
      const page = (await ctx.app.inject({ method: 'GET', url })).json();
      seen.push(...page.items.map((e: { slug: string }) => e.slug));
      cursor = page.nextCursor;
    } while (cursor);
    expect(seen).toEqual(['show-1', 'show-2', 'show-3', 'show-4', 'show-5']);
  });

  it('lists one city and the cities on sale (C12, C13), the cities route not taken for an id', async () => {
    const shows = [
      ['quito-1', 'Quito', '2027-01-01T20:00:00Z'],
      ['quito-2', 'QUITO', '2027-01-02T20:00:00Z'],
      ['cuenca-1', 'Cuenca', '2027-01-03T20:00:00Z'],
    ] as const;
    for (const [slug, city, startsAt] of shows) {
      const created = await ctx.app.inject({ method: 'POST', url: '/v1/events', headers: org, payload: eventInput({ slug, startsAt, venue: { name: 'Hall', city } }) });
      await ctx.app.inject({ method: 'POST', url: `/v1/events/${created.json().id}/publish`, headers: org });
    }
    const quito = (await ctx.app.inject({ method: 'GET', url: '/v1/events?status=published&city=quito' })).json();
    expect(quito.items.map((e: { slug: string }) => e.slug)).toEqual(['quito-1', 'quito-2']);
    const cities = await ctx.app.inject({ method: 'GET', url: '/v1/events/cities' });
    expect(cities.statusCode).toBe(200);
    expect(cities.json()).toEqual({
      items: [
        { key: 'quito', name: 'Quito', events: 2 },
        { key: 'cuenca', name: 'Cuenca', events: 1 },
      ],
    });
  });

  it('lists events near a point (C14), the near route not taken for an id', async () => {
    const pinned = eventInput({ slug: 'near-quito', venue: { name: 'Hall', city: 'Quito', coordinates: { lat: -0.21289, lng: -78.49428 } } });
    const created = await ctx.app.inject({ method: 'POST', url: '/v1/events', headers: org, payload: pinned });
    await ctx.app.inject({ method: 'POST', url: `/v1/events/${created.json().id}/publish`, headers: org });
    const near = await ctx.app.inject({ method: 'GET', url: '/v1/events/near?lat=-0.21289&lng=-78.49428&radiusKm=1' });
    expect(near.statusCode).toBe(200);
    expect(near.json().items.map((e: { slug: string; distanceMetres: number }) => [e.slug, e.distanceMetres])).toEqual([['near-quito', 0]]);
    for (const q of ['', 'lat=0', 'lat=0&lng=200', 'lat=0&lng=0&radiusKm=0.5', 'lat=0&lng=0&offset=-1', 'lat=0&lng=0&city=quito']) {
      const res = await ctx.app.inject({ method: 'GET', url: `/v1/events/near?${q}` });
      expect(res.statusCode, q).toBe(400);
      expect(res.json().error.code, q).toBe('validation_failed');
    }
  });

  it('rejects a bad from and an empty city', async () => {
    for (const q of ['from=tomorrow', 'city=', 'city=%20%20', 'near=1'])
      expect((await ctx.app.inject({ method: 'GET', url: `/v1/events?${q}` })).statusCode, q).toBe(400);
  });

  it('rejects a bad cursor and an out-of-range limit', async () => {
    expect((await ctx.app.inject({ method: 'GET', url: '/v1/events?cursor=zzz' })).statusCode).toBe(400);
    expect((await ctx.app.inject({ method: 'GET', url: '/v1/events?limit=1000' })).statusCode).toBe(400);
  });
});

describe('GET /v1/events/:id', () => {
  it('returns 404 with the error envelope', async () => {
    const res = await ctx.app.inject({ method: 'GET', url: '/v1/events/missing', headers: { 'x-request-id': 'req-abcdefgh' } });
    expect(res.statusCode).toBe(404);
    expect(res.json().error).toEqual({ code: 'not_found', message: 'event missing not found', request_id: 'req-abcdefgh' });
    expect(res.headers['x-request-id']).toBe('req-abcdefgh');
  });
});

describe('health', () => {
  it('readyz follows the dependency and draining', async () => {
    expect((await ctx.app.inject({ method: 'GET', url: '/readyz' })).statusCode).toBe(200);
    ready = false;
    expect((await ctx.app.inject({ method: 'GET', url: '/readyz' })).statusCode).toBe(503);
    expect((await ctx.app.inject({ method: 'GET', url: '/healthz' })).statusCode).toBe(200);
    ready = true;
    ctx.startDraining();
    expect((await ctx.app.inject({ method: 'GET', url: '/readyz' })).statusCode).toBe(503);
  });
});

describe('cache headers on public reads (B14)', () => {
  const CACHE = 'public, max-age=0, s-maxage=60, stale-while-revalidate=300';

  async function publishedEvent() {
    const created = await ctx.app.inject({ method: 'POST', url: '/v1/events', headers: org, payload: eventInput({ slug: 'cached-show' }) });
    const { id } = created.json() as { id: string };
    await ctx.app.inject({ method: 'POST', url: `/v1/events/${id}/publish`, headers: org });
    return id;
  }

  it('every public read answers with the edge cache headers and an ETag', async () => {
    const id = await publishedEvent();
    for (const url of ['/v1/events', '/v1/events/cities', '/v1/events/near?lat=0&lng=0', `/v1/events/${id}`, '/v1/events/slug/cached-show']) {
      const res = await ctx.app.inject({ method: 'GET', url });
      expect(res.statusCode, url).toBe(200);
      expect(res.headers['cache-control'], url).toBe(CACHE);
      expect(res.headers.etag, url).toMatch(/^"[A-Za-z0-9_-]{27}"$/);
    }
  });

  it('answers 304 with no body to the tag it gave, strong or weak, or *, and 200 to another', async () => {
    const id = await publishedEvent();
    const first = await ctx.app.inject({ method: 'GET', url: `/v1/events/${id}` });
    const etag = first.headers.etag as string;
    for (const ifNoneMatch of [etag, `W/${etag}`, `"other", ${etag}`, '*']) {
      const again = await ctx.app.inject({ method: 'GET', url: `/v1/events/${id}`, headers: { 'if-none-match': ifNoneMatch } });
      expect(again.statusCode, ifNoneMatch).toBe(304);
      expect(again.body, ifNoneMatch).toBe('');
      expect(again.headers.etag).toBe(etag);
      expect(again.headers['cache-control']).toBe(CACHE);
    }
    const stale = await ctx.app.inject({ method: 'GET', url: `/v1/events/${id}`, headers: { 'if-none-match': '"not-this-one"' } });
    expect(stale.statusCode).toBe(200);
    expect(stale.json()).toEqual(first.json());
  });

  it('a changed event gets a new tag', async () => {
    const id = await publishedEvent();
    const before = (await ctx.app.inject({ method: 'GET', url: `/v1/events/${id}` })).headers.etag;
    await ctx.app.inject({ method: 'PATCH', url: `/v1/events/${id}`, headers: org, payload: { version: 2, name: 'Renamed' } });
    const after = await ctx.app.inject({ method: 'GET', url: `/v1/events/${id}`, headers: { 'if-none-match': before as string } });
    expect(after.statusCode).toBe(200);
    expect(after.json().name).toBe('Renamed');
    expect(after.headers.etag).not.toBe(before);
  });

  it('errors, writes and a business’s own reads carry none of it', async () => {
    const created = await ctx.app.inject({ method: 'POST', url: '/v1/events', headers: org, payload: eventInput({ slug: 'a-draft' }) });
    const draft = (created.json() as { id: string }).id;
    const answers = [
      created,
      await ctx.app.inject({ method: 'GET', url: `/v1/events/${draft}` }),
      await ctx.app.inject({ method: 'GET', url: '/v1/events?limit=0' }),
      await ctx.app.inject({ method: 'GET', url: '/v1/events/near?lat=91&lng=0' }),
      await ctx.app.inject({ method: 'GET', url: '/v1/business/events', headers: org }),
    ];
    for (const res of answers) {
      expect(res.headers['cache-control'], res.body).toBeUndefined();
      expect(res.headers.etag, res.body).toBeUndefined();
    }
  });
});
