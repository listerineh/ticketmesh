import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { Ajv2020 } from 'ajv/dist/2020.js';
import addFormats from 'ajv-formats';
import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import { buildApp, type App } from '../src/app.js';
import { EventCreate, capacityOf, type CatalogEvent } from '../src/domain.js';
import { EVENT_PUBLISHED_TYPE, EVENT_PUBLISHED_V2_TYPE, buildPublishedEnvelope } from '../src/events.js';
import { MemoryEventsRepo } from '../src/repo.js';
import { eventInput, eventInputV2 } from './fixtures.js';

// Phase 12: layout v2 (blocks), purchase limits, event by slug and the v2 integration event.

const contracts = fileURLToPath(new URL('../../contracts/events/', import.meta.url));
const ajv = new Ajv2020({ allErrors: true, strict: true });
addFormats.default(ajv);
const validateV2 = ajv.compile(JSON.parse(readFileSync(`${contracts}catalog.event.published.v2.schema.json`, 'utf8')));
const example = JSON.parse(readFileSync(`${contracts}examples/catalog.event.published.v2.json`, 'utf8'));

const published = (input = eventInputV2()): CatalogEvent => ({
  ...input,
  startsAt: '2027-03-07T01:30:00.000Z',
  version: 2,
  id: '7c9e6679-7425-40de-944b-e07fc1f90ae8',
  status: 'published',
  capacity: capacityOf(input.seatMap),
  createdBy: 'org-1',
  createdAt: '2027-01-01T00:00:00.000Z',
  updatedAt: '2027-01-01T00:00:00.000Z',
});

describe('layout v2', () => {
  it('accepts blocks, aisles, removed seats and limits', () => {
    expect(EventCreate.safeParse(eventInputV2()).success).toBe(true);
    expect(EventCreate.safeParse(eventInputV2({ limits: { onePerAccount: true } })).success).toBe(true);
  });

  it('counts existing seats plus standing capacity', () => {
    expect(capacityOf(eventInputV2().seatMap)).toBe(10 + 12 + 120);
  });

  const seated = (row: object) => ({
    seatMap: { blocks: [{ kind: 'seated', id: 'a', name: 'A', priceCents: 1, rows: [{ label: 'A', seats: 4, ...row }] }] },
  });
  it.each([
    ['an aisle after the last seat', seated({ gaps: [4] })],
    ['a removed seat beyond the row', seated({ removed: [5] })],
    ['a row with every seat removed', seated({ removed: [1, 2, 3, 4] })],
    ['a standing zone without capacity', { seatMap: { blocks: [{ kind: 'standing', id: 'p', name: 'P', priceCents: 1 }] } }],
    ['an unknown block kind', { seatMap: { blocks: [{ kind: 'boxes', id: 'p', name: 'P', priceCents: 1 }] } }],
    ['duplicate block ids', { seatMap: { blocks: [
      { kind: 'standing', id: 'p', name: 'P', priceCents: 1, capacity: 1 },
      { kind: 'standing', id: 'p', name: 'Q', priceCents: 1, capacity: 1 },
    ] } }],
    ['both limits at once', { limits: { maxPerOrder: 2, onePerAccount: true } }],
    ['a limit of zero', { limits: { maxPerOrder: 0 } }],
  ])('rejects %s', (_name, patch) => {
    expect(EventCreate.safeParse({ ...eventInputV2(), ...(patch as object) }).success).toBe(false);
  });
});

describe('catalog.event.published v2 contract', () => {
  it('an event with blocks publishes v2, and it validates', () => {
    const env = buildPublishedEnvelope(published(), new Date('2027-01-10T15:04:05Z'));
    expect(env.type).toBe(EVENT_PUBLISHED_V2_TYPE);
    expect(validateV2(env), JSON.stringify(validateV2.errors)).toBe(true);
  });

  it('carries the owning business when there is one, and still validates', () => {
    const env = buildPublishedEnvelope(published(), new Date('2027-01-10T15:04:05Z'), 'biz-1');
    expect(env.data.businessId).toBe('biz-1');
    expect(validateV2(env), JSON.stringify(validateV2.errors)).toBe(true);
  });

  it('an event with sections still publishes v1, for consumers that only know v1', () => {
    expect(buildPublishedEnvelope(published(eventInput()), new Date()).type).toBe(EVENT_PUBLISHED_TYPE);
  });

  it('leaks no names or venue, and carries the limits', () => {
    const env = buildPublishedEnvelope(published(), new Date());
    expect(Object.keys(env.data).sort()).toEqual(['capacity', 'currency', 'eventId', 'limits', 'seatMap', 'slug', 'startsAt']);
    expect(JSON.stringify(env.data)).not.toContain('Platea');
  });

  it('the shared example validates (inventory decodes the same file)', () => {
    expect(validateV2(example), JSON.stringify(validateV2.errors)).toBe(true);
  });

  it.each([
    ['a standing block with rows', (e: Record<string, any>) => { e.data.seatMap.blocks[1].rows = []; }],
    ['a seated block without rows', (e: Record<string, any>) => { delete e.data.seatMap.blocks[0].rows; }],
    ['a v1 type', (e: Record<string, any>) => { e.type = 'ticketmesh.catalog.event.published.v1'; }],
    ['a block name', (e: Record<string, any>) => { e.data.seatMap.blocks[0].name = 'Platea'; }],
  ])('rejects %s', (_name, mutate) => {
    const e = structuredClone(example);
    mutate(e);
    expect(validateV2(e)).toBe(false);
  });
});

describe('GET /v1/events/slug/:slug', () => {
  let ctx: App;
  beforeEach(() => { ctx = buildApp({ repo: new MemoryEventsRepo(), ping: async () => {} }); });
  afterEach(async () => { await ctx.app.close(); });

  it('reads an event by slug, with its blocks and limits', async () => {
    const created = await ctx.app.inject({ method: 'POST', url: '/v1/events', headers: { 'x-user-id': 'org-1', 'x-business-id': 'biz-1' }, payload: eventInputV2() });
    expect(created.statusCode).toBe(201);
    expect(created.json().capacity).toBe(142);
    // A draft is not public: publish it first.
    await ctx.app.inject({ method: 'POST', url: `/v1/events/${created.json().id}/publish`, headers: { 'x-user-id': 'org-1', 'x-business-id': 'biz-1' } });
    const res = await ctx.app.inject({ method: 'GET', url: '/v1/events/slug/sample-band-live' });
    expect(res.statusCode).toBe(200);
    expect(res.json()).toMatchObject({ id: created.json().id, limits: { maxPerOrder: 6 } });
    expect(res.json().seatMap.blocks).toHaveLength(2);
  });

  it('an unknown slug is a 404 in the error envelope', async () => {
    const res = await ctx.app.inject({ method: 'GET', url: '/v1/events/slug/nothing-here' });
    expect(res.statusCode).toBe(404);
    expect(res.json().error.code).toBe('not_found');
  });
});
