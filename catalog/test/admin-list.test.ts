import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import { buildApp, type App } from '../src/app.js';
import { nameSearch } from '../src/domain.js';
import { MemoryEventsRepo } from '../src/repo.js';
import { eventInput } from './fixtures.js';

// C21 (F6 slice b): an admin reads every event of every business, in any status, by its date.
const BIZ_A = 'c0000000-0000-4000-8000-00000000000a';
const BIZ_B = 'c0000000-0000-4000-8000-00000000000b';
const memberOf = (biz: string) => ({ 'x-user-id': `org-${biz.slice(-1)}`, 'x-user-roles': 'business', 'x-business-id': biz });
const admin = { 'x-user-id': 'admin-1', 'x-user-roles': 'admin' };
let ctx: App;

beforeEach(() => {
  ctx = buildApp({ repo: new MemoryEventsRepo(), ping: async () => {} });
});
afterEach(async () => {
  await ctx.app.close();
});

async function create(slug: string, name: string, startsAt: string, biz = BIZ_A): Promise<string> {
  const res = await ctx.app.inject({
    method: 'POST',
    url: '/v1/events',
    headers: memberOf(biz),
    payload: eventInput({ slug, name, startsAt }),
  });
  expect(res.statusCode).toBe(201);
  return res.json().id as string;
}

type Row = { id: string; status: string; businessId: string; startsAt: string };
const list = async (query = '', headers: Record<string, string> = admin) => {
  const res = await ctx.app.inject({ url: `/v1/admin/events${query}`, headers });
  return { status: res.statusCode, body: res.json() as { items: Row[]; nextCursor: string | null; error?: { code: string } } };
};

describe('GET /v1/admin/events', () => {
  it('lists every business’s events in any status, latest date first, each with its business', async () => {
    const early = await create('early', 'Early show', '2027-01-10T20:00:00Z');
    const late = await create('late', 'Late show', '2027-05-10T20:00:00Z', BIZ_B);
    const mid = await create('mid', 'Mid show', '2027-03-10T20:00:00Z');
    await ctx.app.inject({ method: 'POST', url: `/v1/events/${mid}/publish`, headers: memberOf(BIZ_A) });
    const { status, body } = await list();
    expect(status).toBe(200);
    expect(body.items.map((e) => [e.id, e.status, e.businessId])).toEqual([
      [late, 'draft', BIZ_B],
      [mid, 'published', BIZ_A],
      [early, 'draft', BIZ_A],
    ]);
    expect(body.nextCursor).toBeNull();
  });

  it('filters by status, business and name, case and accents ignored; blanks are no filter', async () => {
    const cumbia = await create('cumbia', 'Noche de Cumbia', '2027-02-01T20:00:00Z');
    const rumi = await create('rumi', 'Concierto en el Coliseo Rumiñahui', '2027-02-02T20:00:00Z', BIZ_B);
    await ctx.app.inject({ method: 'POST', url: `/v1/events/${cumbia}/publish`, headers: memberOf(BIZ_A) });
    const ids = async (q: string) => (await list(q)).body.items.map((e) => e.id);
    expect(await ids('?status=published')).toEqual([cumbia]);
    expect(await ids(`?business=${BIZ_B}`)).toEqual([rumi]);
    expect(await ids('?q=NOCHE%20DE%20CÚMBIA')).toEqual([cumbia]);
    expect(await ids('?q=rumina')).toEqual([rumi]);
    expect(await ids('?q=.*')).toEqual([]);
    expect(await ids('?status=&business=&q=%20')).toEqual([rumi, cumbia]);
  });

  it('pages by the date cursor without losing or repeating one', async () => {
    const made = [];
    for (const m of [1, 2, 3, 4, 5]) made.push(await create(`s-${m}`, `Show ${m}`, `2027-0${m}-01T20:00:00Z`));
    const seen: string[] = [];
    let cursor: string | null = null;
    do {
      const page = await list(`?limit=2${cursor ? `&cursor=${cursor}` : ''}`);
      seen.push(...page.body.items.map((e) => e.id));
      cursor = page.body.nextCursor;
    } while (cursor);
    expect(seen).toEqual([...made].reverse());
  });

  it('refuses bad filters and a foreign cursor, and anyone but an admin', async () => {
    for (const bad of ['?status=sold', '?business=biz-1', `?q=${'x'.repeat(81)}`, '?limit=0', '?other=1']) {
      const { status, body } = await list(bad);
      expect([bad, status, body.error?.code]).toEqual([bad, 400, 'validation_failed']);
    }
    expect((await list('?cursor=nope')).body.error?.code).toBe('invalid_cursor');
    expect((await list('', memberOf(BIZ_A))).status).toBe(403);
    expect((await list('', {})).status).toBe(401);
  });
});

describe('GET /v1/admin/events/{id}', () => {
  it('reads one event with its business, in any status; unknown is 404', async () => {
    const id = await create('one', 'One show', '2027-02-01T20:00:00Z', BIZ_B);
    const res = await ctx.app.inject({ url: `/v1/admin/events/${id}`, headers: admin });
    expect(res.statusCode).toBe(200);
    expect(res.json()).toMatchObject({ id, status: 'draft', businessId: BIZ_B });
    expect((await ctx.app.inject({ url: '/v1/admin/events/nope', headers: admin })).statusCode).toBe(404);
    expect((await ctx.app.inject({ url: `/v1/admin/events/${id}`, headers: memberOf(BIZ_B) })).statusCode).toBe(403);
  });
});

describe('nameSearch', () => {
  it('folds accents and case, and escapes everything else', () => {
    expect(new RegExp(nameSearch('Niño'), 'i').test('NIÑO feliz')).toBe(true);
    expect(new RegExp(nameSearch('nino'), 'i').test('Niño')).toBe(true);
    expect(nameSearch('a.b(c)')).toBe('[aáàâäãAÁÀÂÄÃ]\\.b\\([cçCÇ]\\)');
  });
});
