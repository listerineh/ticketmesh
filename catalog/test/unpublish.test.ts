import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { Ajv2020 } from 'ajv/dist/2020.js';
import addFormats from 'ajv-formats';
import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import { buildApp, type App } from '../src/app.js';
import { EVENT_UNPUBLISHED_SUBJECT } from '../src/events.js';
import { MemoryEventsRepo } from '../src/repo.js';
import { eventInput } from './fixtures.js';

// C22 and C24 (F6 slice b): an admin takes a published event off sale, and the audit log says who,
// when and why. The message for inventory is written with them (the outbox, here in memory).
const contracts = fileURLToPath(new URL('../../contracts/', import.meta.url));
const ajv = new Ajv2020({ allErrors: true, strict: true });
addFormats.default(ajv);
const schema = (path: string) => ajv.compile(JSON.parse(readFileSync(`${contracts}${path}`, 'utf8')));
const adminEvent = schema('http/admin.event.v1.schema.json');
const auditPage = schema('http/admin.audit-page.v1.schema.json');
const unpublished = schema('events/catalog.event.unpublished.v1.schema.json');

const BIZ_A = 'c0000000-0000-4000-8000-00000000000a';
const BIZ_B = 'c0000000-0000-4000-8000-00000000000b';
const ADMIN_ID = 'b0000000-0000-4000-8000-000000000003';
const memberOf = (biz: string) => ({ 'x-user-id': `org-${biz.slice(-1)}`, 'x-user-roles': 'business', 'x-business-id': biz });
const admin = { 'x-user-id': ADMIN_ID, 'x-user-roles': 'admin', 'x-user-email': 'admin@sample.test' };
let repo: MemoryEventsRepo;
let ctx: App;

beforeEach(() => {
  repo = new MemoryEventsRepo();
  ctx = buildApp({ repo, ping: async () => {} });
});
afterEach(async () => {
  await ctx.app.close();
});

async function published(slug: string, biz = BIZ_A): Promise<string> {
  const created = await ctx.app.inject({ method: 'POST', url: '/v1/events', headers: memberOf(biz), payload: eventInput({ slug, name: `Show ${slug}` }) });
  const { id } = created.json() as { id: string };
  const res = await ctx.app.inject({ method: 'POST', url: `/v1/events/${id}/publish`, headers: memberOf(biz) });
  expect(res.statusCode).toBe(200);
  return id;
}

const unpublish = (id: string, payload: unknown = { reason: 'The venue cancelled the date.' }, headers: Record<string, string> = admin) =>
  ctx.app.inject({ method: 'POST', url: `/v1/admin/events/${id}/unpublish`, headers, payload: payload as object });

describe('POST /v1/admin/events/:id/unpublish (C22)', () => {
  it('sends the event back to draft, writes the audit row and the message together', async () => {
    const id = await published('off-sale');
    const res = await unpublish(id, { reason: '  The venue cancelled the date.  ' });
    expect(res.statusCode).toBe(200);
    const ev = res.json() as { status: string; version: number; businessId: string };
    expect(adminEvent(ev), JSON.stringify(adminEvent.errors)).toBe(true);
    expect(ev).toMatchObject({ status: 'draft', version: 3, businessId: BIZ_A });

    expect(repo.audit).toHaveLength(1);
    expect(repo.audit[0]).toMatchObject({
      actor: { id: ADMIN_ID, email: 'admin@sample.test' },
      action: 'event.unpublished',
      target: { kind: 'event', id, name: 'Show off-sale', businessId: BIZ_A },
      reason: 'The venue cancelled the date.',
    });
    const message = repo.outbox.at(-1)!;
    expect(message.subject).toBe(EVENT_UNPUBLISHED_SUBJECT);
    expect(unpublished(message.payload), JSON.stringify(unpublished.errors)).toBe(true);
    expect(message.payload).toMatchObject({ subject: id, data: { eventId: id, businessId: BIZ_A, version: 3 } });

    // Off sale: the public no longer reads it; its business sees a draft it may publish again.
    expect((await ctx.app.inject({ url: `/v1/events/${id}` })).statusCode).toBe(404);
    const again = await ctx.app.inject({ method: 'POST', url: `/v1/events/${id}/publish`, headers: memberOf(BIZ_A) });
    expect(again.statusCode).toBe(200);
    expect(again.json()).toMatchObject({ status: 'published', version: 4 });
  });

  it('refuses a draft (409 event_not_published) and an unknown id (404), writing nothing', async () => {
    const created = await ctx.app.inject({ method: 'POST', url: '/v1/events', headers: memberOf(BIZ_A), payload: eventInput({ slug: 'still-draft' }) });
    const draft = (created.json() as { id: string }).id;
    const res = await unpublish(draft);
    expect(res.statusCode).toBe(409);
    expect(res.json().error.code).toBe('event_not_published');
    expect((await unpublish('e0000000-0000-4000-8000-0000000000ff')).statusCode).toBe(404);
    expect(repo.audit).toHaveLength(0);
    expect(repo.outbox.filter((m) => m.subject === EVENT_UNPUBLISHED_SUBJECT)).toHaveLength(0);
  });

  it('wants a reason of 1 to 500 characters', async () => {
    const id = await published('reasons');
    for (const payload of [{}, { reason: '   ' }, { reason: 'x'.repeat(501) }, { reason: 'ok', extra: 1 }]) {
      const res = await unpublish(id, payload);
      expect(res.statusCode, JSON.stringify(payload)).toBe(400);
      expect(res.json().error.code).toBe('validation_failed');
    }
    expect((await unpublish(id, { reason: 'x'.repeat(500) })).statusCode).toBe(200);
  });

  it('is for admins whose token names them: anonymous 401, others 403', async () => {
    const id = await published('guarded');
    expect((await unpublish(id, undefined, {})).statusCode).toBe(401);
    for (const headers of [memberOf(BIZ_A), { 'x-user-id': 'buyer-1', 'x-user-roles': 'buyer' }, { 'x-user-id': ADMIN_ID, 'x-user-roles': 'admin' }]) {
      const res = await unpublish(id, undefined, headers);
      expect(res.statusCode).toBe(403);
      expect(res.json().error.code).toBe('insufficient_role');
    }
    expect(repo.audit).toHaveLength(0);
  });
});

describe('GET /v1/admin/audit (C24)', () => {
  it('lists newest first, by event and by business, page by page', async () => {
    const a1 = await published('a1');
    const a2 = await published('a2');
    const b1 = await published('b1', BIZ_B);
    // Fixed times, so the order does not hang on the clock's resolution.
    await repo.unpublish(a1, { id: ADMIN_ID, email: 'admin@sample.test' }, 'first', undefined, new Date('2026-12-21T10:00:00Z'));
    await repo.unpublish(b1, { id: ADMIN_ID, email: 'admin@sample.test' }, 'second', undefined, new Date('2026-12-21T11:00:00Z'));
    await repo.unpublish(a2, { id: ADMIN_ID, email: 'admin@sample.test' }, 'third', undefined, new Date('2026-12-21T12:00:00Z'));

    const get = async (query: string) => {
      const res = await ctx.app.inject({ url: `/v1/admin/audit${query}`, headers: admin });
      expect(res.statusCode).toBe(200);
      const body = res.json() as { items: Array<{ reason: string }>; nextCursor: string | null };
      expect(auditPage(body), JSON.stringify(auditPage.errors)).toBe(true);
      return body;
    };
    expect((await get('')).items.map((e) => e.reason)).toEqual(['third', 'second', 'first']);
    expect((await get(`?event=${a1}`)).items.map((e) => e.reason)).toEqual(['first']);
    expect((await get(`?business=${BIZ_A}&event=`)).items.map((e) => e.reason)).toEqual(['third', 'first']);

    const one = await get('?limit=2');
    expect(one.items.map((e) => e.reason)).toEqual(['third', 'second']);
    const two = await get(`?limit=2&cursor=${one.nextCursor}`);
    expect(two.items.map((e) => e.reason)).toEqual(['first']);
    expect(two.nextCursor).toBeNull();
  });

  it('refuses a bad filter or cursor (400) and anyone but an admin', async () => {
    expect((await ctx.app.inject({ url: '/v1/admin/audit?event=nope', headers: admin })).statusCode).toBe(400);
    const bad = await ctx.app.inject({ url: '/v1/admin/audit?cursor=nope', headers: admin });
    expect(bad.json().error.code).toBe('invalid_cursor');
    expect((await ctx.app.inject({ url: '/v1/admin/audit' })).statusCode).toBe(401);
    expect((await ctx.app.inject({ url: '/v1/admin/audit', headers: memberOf(BIZ_A) })).statusCode).toBe(403);
  });
});
