import { randomUUID } from 'node:crypto';
import { MongoClient, type Db } from 'mongodb';
import { afterAll, beforeAll, describe, expect, it } from 'vitest';
import { ConflictError } from '../src/domain.js';
import { MongoEventsRepo } from '../src/repo.js';
import { discoveryCases } from './discovery.cases.js';
import { eventInput } from './fixtures.js';

const member = { userId: 'org-1', businessId: 'biz-1' };

// Runs against a real MongoDB. CI sets MONGO_TEST_URL and fails the job if
// this suite is skipped (see .github/workflows/ci.yml).
const url = process.env.MONGO_TEST_URL;

describe.skipIf(!url)('MongoEventsRepo (integration)', () => {
  let client: MongoClient;
  let db: Db;
  let repo: MongoEventsRepo;

  beforeAll(async () => {
    client = new MongoClient(url!, { retryWrites: false, serverSelectionTimeoutMS: 5_000 });
    await client.connect();
    db = client.db(`catalog_it_${randomUUID().slice(0, 8)}`);
    repo = new MongoEventsRepo(db, client);
    await repo.ensureIndexes();
  });

  afterAll(async () => {
    await db?.dropDatabase();
    await client?.close();
  });

  it('round-trips an event with dates as BSON dates', async () => {
    const created = await repo.create(eventInput({ slug: 'round-trip' }), member);
    expect(await repo.get(created.id)).toEqual(created);
    const raw = await db.collection('events').findOne({ _id: created.id as never });
    expect(raw?.startsAt).toBeInstanceOf(Date);
    // The owning business is stored, never shown (ADR 0010).
    expect(raw?.businessId).toBe('biz-1');
    expect(created).not.toHaveProperty('businessId');
  });

  it('stores a pin as GeoJSON too, longitude first, and drops it with the pin (C15)', async () => {
    const venue = { name: 'Hall', city: 'Quito', coordinates: { lat: -0.21289, lng: -78.49428 } };
    const created = await repo.create(eventInput({ slug: 'geo', venue }), member);
    const raw = () => db.collection('events').findOne({ _id: created.id as never });
    expect((await raw())?.location).toEqual({ type: 'Point', coordinates: [-78.49428, -0.21289] });
    await repo.patch(created.id, { version: 1, venue: { ...venue, coordinates: { lat: -2.9, lng: -79 } } }, member);
    expect((await raw())?.location).toEqual({ type: 'Point', coordinates: [-79, -2.9] });
    await repo.patch(created.id, { version: 2, venue: { name: 'Hall', city: 'Quito' } }, member);
    expect(await raw()).not.toHaveProperty('location');
    expect(await raw()).not.toHaveProperty('venue.coordinates');
  });

  it('enforces unique slugs with the index, even under concurrency', async () => {
    const results = await Promise.allSettled(Array.from({ length: 10 }, () => repo.create(eventInput({ slug: 'race' }), member)));
    expect(results.filter((r) => r.status === 'fulfilled')).toHaveLength(1);
    const rejected = results.filter((r): r is PromiseRejectedResult => r.status === 'rejected');
    expect(rejected).toHaveLength(9);
    expect(rejected.every((r) => r.reason instanceof ConflictError)).toBe(true);
  });

  it('pages by (startsAt, id) including ties on startsAt', async () => {
    const tie = '2030-01-01T00:00:00Z';
    // The public list shows published events only.
    for (let i = 0; i < 5; i++) {
      const ev = await repo.create(eventInput({ slug: `tie-${i}`, startsAt: tie }), member);
      await repo.publish(ev.id, member);
    }
    const seen: string[] = [];
    let cursor: string | undefined;
    for (;;) {
      const page = await repo.list({ limit: 2, ...(cursor ? { cursor } : {}) });
      seen.push(...page.items.filter((e) => e.slug.startsWith('tie-')).map((e) => e.slug));
      if (!page.nextCursor) break;
      cursor = page.nextCursor;
    }
    expect(seen.sort()).toEqual(['tie-0', 'tie-1', 'tie-2', 'tie-3', 'tie-4']);
  });

  it('filters by status using the compound index', async () => {
    await repo.create(eventInput({ slug: `still-draft-${randomUUID().slice(0, 8)}` }), member);
    const page = await repo.list({ status: 'published', limit: 100 });
    expect(page.items.length).toBeGreaterThan(0);
    expect(page.items.every((e) => e.status === 'published')).toBe(true);
    const plan = await db.collection('events').find({ status: 'draft' }).sort({ startsAt: 1, _id: 1 }).explain();
    expect(JSON.stringify(plan)).toContain('status_startsAt');
  });

  it('lists a business’s events, every status, newest first, by the business index', async () => {
    const biz = `biz-${randomUUID().slice(0, 8)}`;
    const ids: string[] = [];
    for (const n of [0, 1, 2]) {
      ids.push((await repo.create(eventInput({ slug: `${biz}-${n}` }), { userId: 'org-1', businessId: biz })).id);
      await new Promise((r) => setTimeout(r, 5));
    }
    await repo.publish(ids[1]!, { userId: 'org-1', businessId: biz });
    const one = await repo.listByBusiness(biz, { limit: 2 });
    expect(one.items.map((e) => e.id)).toEqual([ids[2], ids[1]]);
    expect(one.items.map((e) => e.status)).toEqual(['draft', 'published']);
    const two = await repo.listByBusiness(biz, { limit: 2, cursor: one.nextCursor! });
    expect(two).toEqual({ items: [expect.objectContaining({ id: ids[0] })], nextCursor: null });
    expect(await repo.listByBusiness('biz-nobody', { limit: 2 })).toEqual({ items: [], nextCursor: null });
    const plan = await db.collection('events').find({ businessId: biz }).sort({ createdAt: -1, _id: -1 }).explain();
    expect(JSON.stringify(plan)).toContain('business_createdAt');
  });

  it('lists every event for admins by date, latest first, filtered, by the business index (C21)', async () => {
    const biz = randomUUID();
    const tag = biz.slice(0, 8);
    const at = (m: number) => `2031-0${m}-01T20:00:00Z`;
    const ids: string[] = [];
    for (const [m, name] of [[1, `Árbol ${tag}`], [2, `Plain ${tag}`], [3, `Arbol ${tag} two`]] as const)
      ids.push((await repo.create(eventInput({ slug: `${tag}-${m}`, name, startsAt: at(m) }), { userId: 'org-1', businessId: biz })).id);
    await repo.publish(ids[1]!, { userId: 'org-1', businessId: biz });
    const one = await repo.adminList({ business: biz, limit: 2 });
    expect(one.items.map((e) => [e.id, e.businessId])).toEqual([[ids[2], biz], [ids[1], biz]]);
    const two = await repo.adminList({ business: biz, limit: 2, cursor: one.nextCursor! });
    expect(two).toEqual({ items: [expect.objectContaining({ id: ids[0] })], nextCursor: null });
    expect((await repo.adminList({ business: biz, status: 'published', limit: 10 })).items.map((e) => e.id)).toEqual([ids[1]]);
    expect((await repo.adminList({ q: `ARBOL ${tag}`, limit: 10 })).items.map((e) => e.id)).toEqual([ids[2], ids[0]]);
    expect(await repo.adminGet(ids[0]!)).toMatchObject({ id: ids[0], businessId: biz, status: 'draft' });
    expect(await repo.adminGet('nope')).toBeNull();
    const plan = await db.collection('events').find({ businessId: biz }).sort({ startsAt: -1, _id: -1 }).explain();
    expect(JSON.stringify(plan)).toContain('business_startsAt');
  });

  it('unpublishes in one transaction: draft, audit row and outbox message together (C22, C24)', async () => {
    const biz = randomUUID();
    const owner = { userId: 'org-1', businessId: biz };
    const ev = await repo.create(eventInput({ slug: `off-${biz.slice(0, 8)}` }), owner);
    await repo.publish(ev.id, owner);
    const actor = { id: randomUUID(), email: 'admin@sample.test' };
    const done = await repo.unpublish(ev.id, actor, 'The venue cancelled.');
    expect(done).toMatchObject({ status: 'draft', version: 3, businessId: biz });
    await expect(repo.unpublish(ev.id, actor, 'again')).rejects.toThrow('not published');
    const audit = await repo.auditList({ event: ev.id, limit: 10 });
    expect(audit.items).toEqual([expect.objectContaining({ actor, reason: 'The venue cancelled.', target: expect.objectContaining({ id: ev.id, businessId: biz }) })]);
    expect(await db.collection('outbox').countDocuments({ subject: 'catalog.event.unpublished', 'payload.subject': ev.id })).toBe(1);
    const plan = await db.collection('audit').find({ 'target.businessId': biz }).sort({ at: -1, _id: -1 }).explain();
    expect(JSON.stringify(plan)).toContain('business_at');
  });

  it('cancels in one transaction, once, even with two admins at the same time (C23)', async () => {
    const biz = randomUUID();
    const owner = { userId: 'org-1', businessId: biz };
    const actor = { id: randomUUID(), email: 'admin@sample.test' };
    const slug = `cancel-${biz.slice(0, 8)}`;
    const ev = await repo.create(eventInput({ slug }), owner);
    await expect(repo.cancel(ev.id, actor, 'too early')).rejects.toThrow('never published');
    await repo.publish(ev.id, owner);
    await repo.unpublish(ev.id, actor, 'off sale first');
    const [a, b] = await Promise.all([repo.cancel(ev.id, actor, 'one'), repo.cancel(ev.id, actor, 'two')]);
    expect(a).toEqual(b);
    expect(a).toMatchObject({ status: 'cancelled', version: 4, businessId: biz });
    expect(['one', 'two']).toContain(a.cancellation?.reason);
    expect((await repo.getBySlug(slug))?.cancellation).toEqual(a.cancellation);
    expect((await repo.auditList({ event: ev.id, limit: 10 })).items.map((e) => e.action)).toEqual(['event.cancelled', 'event.unpublished']);
    expect(await db.collection('outbox').countDocuments({ subject: 'catalog.event.cancelled', 'payload.subject': ev.id })).toBe(1);
    await expect(repo.publish(ev.id, owner)).rejects.toThrow('cancelled, not draft');
    expect((await repo.list({ status: 'cancelled', limit: 100 })).items).toEqual([]);
  });

  it('the public list never has a draft', async () => {
    const draft = await repo.create(eventInput({ slug: `hidden-${randomUUID().slice(0, 8)}` }), member);
    const seen: string[] = [];
    for (let cursor: string | undefined, n = 0; n < 100; n++) {
      const page = await repo.list({ limit: 100, ...(cursor ? { cursor } : {}) });
      seen.push(...page.items.map((e) => e.status));
      if (!page.nextCursor) break;
      cursor = page.nextCursor;
    }
    expect(seen).not.toContain('draft');
    expect(await repo.list({ status: 'draft', limit: 10 })).toEqual({ items: [], nextCursor: null });
    expect((await repo.get(draft.id))?.status).toBe('draft');
  });

  it('backfills the city key of events saved before C12, once', async () => {
    const created = await repo.create(eventInput({ slug: 'before-c12', venue: { name: 'Hall', city: 'Bogotá' } }), member);
    const events = db.collection('events');
    await events.updateOne({ _id: created.id as never }, { $unset: { cityKey: '' } });
    expect(await repo.backfillCityKeys()).toBeGreaterThanOrEqual(1);
    expect((await events.findOne({ _id: created.id as never }))?.cityKey).toBe('bogota');
    expect(await repo.backfillCityKeys()).toBe(0);
  });

  it('a city list uses the status, city and date index', async () => {
    const plan = await db
      .collection('events')
      .find({ $and: [{ status: 'published' }, { startsAt: { $gte: new Date() } }, { cityKey: 'quito' }] })
      .sort({ startsAt: 1, _id: 1 })
      .explain();
    expect(JSON.stringify(plan.queryPlanner.winningPlan)).toContain('status_city_startsAt');
  });

  const fresh: Db[] = [];
  afterAll(async () => {
    for (const d of fresh) await d.dropDatabase();
  });
  discoveryCases('MongoEventsRepo', async () => {
    const d = client.db(`catalog_it_${randomUUID().slice(0, 8)}`);
    fresh.push(d);
    const r = new MongoEventsRepo(d, client);
    await r.ensureIndexes();
    return r;
  });
});
