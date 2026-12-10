import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { buildApp, type App } from '../src/app.js';
import { MemoryEventsRepo } from '../src/repo.js';
import { eventInput } from './fixtures.js';

// C11 (F3 slice b): a business lists its own events in every status, newest first; the public
// never reads a draft (decided 2026-12-09).
const member = { 'x-user-id': 'org-1', 'x-business-id': 'biz-1' };
const colleague = { 'x-user-id': 'org-3', 'x-business-id': 'biz-1' };
const rival = { 'x-user-id': 'org-2', 'x-business-id': 'biz-2' };
let ctx: App;
let clock: number;

beforeEach(() => {
  ctx = buildApp({ repo: new MemoryEventsRepo(), ping: async () => {} });
  clock = Date.parse('2026-12-10T12:00:00Z');
  vi.useFakeTimers({ toFake: ['Date'] });
});
afterEach(async () => {
  vi.useRealTimers();
  await ctx.app.close();
});

async function create(slug: string, headers = member): Promise<string> {
  // Distinct creation times, so "newest first" is the order the test made them in, reversed.
  vi.setSystemTime((clock += 1_000));
  const res = await ctx.app.inject({ method: 'POST', url: '/v1/events', headers, payload: eventInput({ slug }) });
  expect(res.statusCode).toBe(201);
  return res.json().id as string;
}

const publish = (id: string) => ctx.app.inject({ method: 'POST', url: `/v1/events/${id}/publish`, headers: member });
const mine = (query = '', headers: Record<string, string> = member) =>
  ctx.app.inject({ url: `/v1/business/events${query}`, headers });

describe('GET /v1/business/events', () => {
  it('lists my business’s events in every status, newest first, a colleague’s included', async () => {
    const a = await create('a-show');
    const b = await create('b-show', colleague);
    const c = await create('c-show');
    await create('rival-show', rival);
    await publish(b);
    const res = await mine();
    expect(res.statusCode).toBe(200);
    const page = res.json() as { items: Array<{ id: string; status: string }>; nextCursor: string | null };
    expect(page.items.map((e) => [e.id, e.status])).toEqual([[c, 'draft'], [b, 'published'], [a, 'draft']]);
    expect(page.nextCursor).toBeNull();
    expect(JSON.stringify(page)).not.toContain('businessId');
  });

  it('pages by the cursor; an event created between pages neither repeats nor skips one', async () => {
    const ids = [];
    for (const n of [1, 2, 3]) ids.push(await create(`show-${n}`));
    const one = (await mine('?limit=2')).json() as { items: Array<{ id: string }>; nextCursor: string };
    expect(one.items.map((e) => e.id)).toEqual([ids[2], ids[1]]);
    const newer = await create('show-new');
    const two = (await mine(`?limit=2&cursor=${one.nextCursor}`)).json() as { items: Array<{ id: string }>; nextCursor: null };
    expect(two.items.map((e) => e.id)).toEqual([ids[0]]);
    expect(two.nextCursor).toBeNull();
    expect(((await mine('?limit=1')).json() as { items: Array<{ id: string }> }).items[0]?.id).toBe(newer);
  });

  it('another business sees none of mine; no business is 403; no identity is 401', async () => {
    await create('mine-only');
    expect((await mine('', rival)).json()).toEqual({ items: [], nextCursor: null });
    const buyer = await mine('', { 'x-user-id': 'buyer-1' });
    expect([buyer.statusCode, buyer.json().error.code]).toEqual([403, 'forbidden']);
    expect((await ctx.app.inject({ url: '/v1/business/events' })).statusCode).toBe(401);
  });

  it('a cursor that is not ours, a limit out of range or an unknown field is a 400', async () => {
    const bad = await mine('?cursor=not-a-cursor');
    expect([bad.statusCode, bad.json().error.code]).toEqual([400, 'invalid_cursor']);
    // The public list's cursor (startsAt) is not this list's cursor (createdAt).
    const publicCursor = Buffer.from(JSON.stringify({ s: '2027-01-01T00:00:00.000Z', i: 'x' })).toString('base64url');
    expect((await mine(`?cursor=${publicCursor}`)).statusCode).toBe(400);
    expect((await mine('?limit=101')).statusCode).toBe(400);
    expect((await mine('?status=draft')).statusCode).toBe(400);
  });
});

describe('public reads never show a draft', () => {
  it('a draft is 404 by id and by slug, and is not listed, even when asked for', async () => {
    const draft = await create('still-draft');
    const live = await create('now-live');
    await publish(live);
    expect((await ctx.app.inject({ url: `/v1/events/${draft}` })).statusCode).toBe(404);
    expect((await ctx.app.inject({ url: '/v1/events/slug/still-draft' })).statusCode).toBe(404);
    expect((await ctx.app.inject({ url: `/v1/events/${live}` })).statusCode).toBe(200);
    const all = (await ctx.app.inject({ url: '/v1/events' })).json() as { items: Array<{ id: string }> };
    expect(all.items.map((e) => e.id)).toEqual([live]);
    expect((await ctx.app.inject({ url: '/v1/events?status=draft' })).json()).toEqual({ items: [], nextCursor: null });
  });
});
