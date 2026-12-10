import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { buildApp, type App } from '../src/app.js';
import { MemoryEventsRepo } from '../src/repo.js';
import { MemoryVenuesRepo } from '../src/venues.js';
import { venueInput } from './fixtures.js';

// C10 (TicketStudio F3 slice c): a business keeps its venues and their saved layouts. Another
// business gets 404; a save carries the version it read, and a stale one is 409.
const member = { 'x-user-id': 'org-1', 'x-business-id': 'biz-1' };
const colleague = { 'x-user-id': 'org-3', 'x-business-id': 'biz-1' };
const rival = { 'x-user-id': 'org-2', 'x-business-id': 'biz-2' };
const buyer = { 'x-user-id': 'buyer-1' };


let ctx: App;
let clock: number;
beforeEach(() => {
  ctx = buildApp({ repo: new MemoryEventsRepo(), venues: new MemoryVenuesRepo(), ping: async () => {} });
  clock = Date.parse('2026-12-10T12:00:00Z');
  vi.useFakeTimers({ toFake: ['Date'] });
});
afterEach(async () => {
  vi.useRealTimers();
  await ctx.app.close();
});

const tick = () => vi.setSystemTime((clock += 1_000));
async function create(headers = member, over: Record<string, unknown> = {}) {
  tick();
  const res = await ctx.app.inject({ method: 'POST', url: '/v1/business/venues', headers, payload: venueInput(over) });
  expect(res.statusCode).toBe(201);
  return res.json() as { id: string; version: number; name: string; createdAt: string };
}
const put = (id: string, payload: Record<string, unknown>, headers: Record<string, string> = member) => {
  tick();
  return ctx.app.inject({ method: 'PUT', url: `/v1/business/venues/${id}`, headers, payload });
};

describe('the venue library (C10)', () => {
  it('creates a venue at version 1, and a colleague reads it; the business never shows', async () => {
    const venue = await create();
    expect(venue).toMatchObject({ version: 1, name: 'Spec hall' });
    const res = await ctx.app.inject({ url: `/v1/business/venues/${venue.id}`, headers: colleague });
    expect(res.statusCode).toBe(200);
    expect(res.json()).toEqual(venue);
    expect(res.body).not.toContain('biz-1');
  });

  it('another business gets 404 for my venue, reading or saving, and it stays as it was', async () => {
    const venue = await create();
    const read = await ctx.app.inject({ url: `/v1/business/venues/${venue.id}`, headers: rival });
    expect([read.statusCode, read.json().error.code]).toEqual([404, 'not_found']);
    const save = await put(venue.id, { ...venueInput({ name: 'Taken' }), version: 1 }, rival);
    expect(save.statusCode).toBe(404);
    const mine = await ctx.app.inject({ url: `/v1/business/venues/${venue.id}`, headers: member });
    expect(mine.json()).toMatchObject({ name: 'Spec hall', version: 1 });
  });

  it('a save with the version it read wins once; the same version again is 409', async () => {
    const venue = await create();
    const first = await put(venue.id, { ...venueInput({ name: 'Renamed' }), version: 1 });
    expect(first.statusCode).toBe(200);
    expect(first.json()).toMatchObject({ version: 2, name: 'Renamed', createdAt: venue.createdAt });
    const second = await put(venue.id, { ...venueInput({ name: 'Other tab' }), version: 1 }, colleague);
    expect([second.statusCode, second.json().error.code]).toEqual([409, 'conflict']);
    const now = await ctx.app.inject({ url: `/v1/business/venues/${venue.id}`, headers: member });
    expect(now.json()).toMatchObject({ name: 'Renamed', version: 2 });
  });

  it('a save without coordinates removes them', async () => {
    const venue = await create();
    const { coordinates: _, ...withoutCoordinates } = venueInput();
    const saved = await put(venue.id, { ...withoutCoordinates, version: 1 });
    expect(saved.json()).not.toHaveProperty('coordinates');
  });

  it('lists my business’s venues, the last changed first, across pages', async () => {
    const a = await create();
    const b = await create(colleague);
    const c = await create();
    await create(rival);
    await put(a.id, { ...venueInput(), version: 1 });
    const one = await ctx.app.inject({ url: '/v1/business/venues?limit=2', headers: member });
    const page = one.json() as { items: Array<{ id: string }>; nextCursor: string };
    expect(page.items.map((v) => v.id)).toEqual([a.id, c.id]);
    const two = await ctx.app.inject({ url: `/v1/business/venues?limit=2&cursor=${page.nextCursor}`, headers: member });
    expect(two.json()).toMatchObject({ items: [{ id: b.id }], nextCursor: null });
    const bad = await ctx.app.inject({ url: '/v1/business/venues?cursor=nope', headers: member });
    expect([bad.statusCode, bad.json().error.code]).toEqual([400, 'invalid_cursor']);
  });

  it('only a business member: 401 without identity, 403 for a buyer', async () => {
    const anon = await ctx.app.inject({ url: '/v1/business/venues' });
    expect(anon.statusCode).toBe(401);
    for (const req of [
      { url: '/v1/business/venues' },
      { method: 'POST' as const, url: '/v1/business/venues', payload: venueInput() },
    ]) {
      const res = await ctx.app.inject({ ...req, headers: buyer });
      expect([res.statusCode, res.json().error.code]).toEqual([403, 'forbidden']);
    }
  });

  it.each([
    ['a price on a block', { layouts: [{ id: 'x', name: 'X', blocks: [{ kind: 'standing', id: 'p', name: 'P', capacity: 5, priceCents: 100 }] }] }, 'layouts.0.blocks.0'],
    ['two blocks with one id', { layouts: [{ id: 'x', name: 'X', blocks: [{ kind: 'standing', id: 'p', name: 'P', capacity: 5 }, { kind: 'standing', id: 'p', name: 'Q', capacity: 5 }] }] }, 'layouts.0.blocks.1.id'],
    ['an aisle after the last seat', { layouts: [{ id: 'x', name: 'X', blocks: [{ kind: 'seated', id: 's', name: 'S', rows: [{ label: 'A', seats: 4, gaps: [4] }] }] }] }, 'layouts.0.blocks.0.rows.0.gaps'],
    ['eleven layouts', { layouts: Array.from({ length: 11 }, (_, i) => ({ id: `l${i}`, name: 'L', blocks: [{ kind: 'standing', id: 'p', name: 'P', capacity: 5 }] })) }, 'layouts'],
    ['a field catalog does not know', { capacity: 3 }, ''],
  ])('refuses %s with 400 and the field', async (_label, over, path) => {
    const res = await ctx.app.inject({ method: 'POST', url: '/v1/business/venues', headers: member, payload: venueInput(over) });
    expect([res.statusCode, res.json().error.code]).toEqual([400, 'validation_failed']);
    expect((res.json().error.details as Array<{ path: string }>).map((d) => d.path)).toContain(path);
  });
});
