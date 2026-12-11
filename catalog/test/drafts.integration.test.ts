import { randomUUID } from 'node:crypto';
import { MongoClient, type Db } from 'mongodb';
import { afterAll, beforeAll, describe, expect, it } from 'vitest';
import { EventCreate, EventPatch, IncompleteError, NotDraftError, NotFoundError, VersionConflictError } from '../src/domain.js';
import { MongoEventsRepo } from '../src/repo.js';
import { eventInputV2 } from './fixtures.js';

// Drafts against a real MongoDB, like repo.integration.test.ts (MONGO_TEST_URL; a replica set,
// since publish runs in a transaction).
const url = process.env.MONGO_TEST_URL;
const member = { userId: 'org-1', businessId: 'biz-1' };
const details = () =>
  EventCreate.parse({ slug: `draft-${randomUUID().slice(0, 8)}`, name: 'Draft', startsAt: '2027-02-13T20:00:00-05:00', currency: 'USD' });
const whole = eventInputV2();

describe.skipIf(!url)('MongoEventsRepo drafts (integration)', () => {
  let client: MongoClient;
  let db: Db;
  let repo: MongoEventsRepo;

  beforeAll(async () => {
    client = new MongoClient(url!, { retryWrites: false, serverSelectionTimeoutMS: 5_000 });
    await client.connect();
    db = client.db(`catalog_drafts_it_${randomUUID().slice(0, 8)}`);
    repo = new MongoEventsRepo(db, client);
    await repo.ensureIndexes();
  });

  afterAll(async () => {
    await db?.dropDatabase();
    await client?.close();
  });

  it('ten patches of one version at once: exactly one wins, the others are version conflicts', async () => {
    const created = await repo.create(details(), member);
    const results = await Promise.allSettled(
      Array.from({ length: 10 }, (_, i) => repo.patch(created.id, EventPatch.parse({ version: 1, name: `Tab ${i}` }), member)),
    );
    const won = results.filter((r) => r.status === 'fulfilled');
    expect(won).toHaveLength(1);
    expect(results.filter((r) => r.status === 'rejected').every((r) => r.reason instanceof VersionConflictError)).toBe(true);
    expect((await repo.getMine(created.id, member))?.version).toBe(2);
  });

  it('round-trips a patch with BSON dates, removes a nulled description, and hides the business', async () => {
    const created = await repo.create(EventCreate.parse({ ...details(), description: 'Soon.' }), member);
    const saved = await repo.patch(
      created.id,
      EventPatch.parse({ version: 1, description: null, venue: whole.venue, seatMap: whole.seatMap, startsAt: '2027-02-14T20:00:00-05:00' }),
      member,
    );
    expect(saved).toMatchObject({ version: 2, capacity: 142, startsAt: '2027-02-15T01:00:00.000Z' });
    expect(saved).not.toHaveProperty('description');
    expect(await repo.getMine(created.id, member)).toEqual(saved);
    const raw = await db.collection('events').findOne({ _id: created.id as never });
    expect(raw?.startsAt).toBeInstanceOf(Date);
    expect(raw).not.toHaveProperty('description');
    expect(raw?.businessId).toBe('biz-1');
    expect(saved).not.toHaveProperty('businessId');
  });

  it('another business gets not found; publish refuses an incomplete draft, then a patch after it is not a draft', async () => {
    const created = await repo.create(details(), member);
    expect(await repo.getMine(created.id, { userId: 'x', businessId: 'biz-2' })).toBeNull();
    await expect(repo.patch(created.id, EventPatch.parse({ version: 1 }), { userId: 'x', businessId: 'biz-2' })).rejects.toBeInstanceOf(NotFoundError);
    await expect(repo.publish(created.id, member)).rejects.toMatchObject({ missing: ['venue', 'seatMap', 'limits'] });
    await expect(repo.publish(created.id, member)).rejects.toBeInstanceOf(IncompleteError);
    await repo.patch(created.id, EventPatch.parse({ version: 1, venue: whole.venue, seatMap: whole.seatMap, limits: whole.limits }), member);
    expect(await repo.publish(created.id, member)).toMatchObject({ status: 'published', version: 3 });
    await expect(repo.patch(created.id, EventPatch.parse({ version: 3, limits: { maxPerOrder: 2 } }), member)).rejects.toBeInstanceOf(NotDraftError);
  });

  it('a published event takes a details patch at its version, refuses the rest, and one of ten at once wins', async () => {
    const created = await repo.create(details(), member);
    await repo.patch(created.id, EventPatch.parse({ version: 1, venue: whole.venue, seatMap: whole.seatMap, limits: whole.limits }), member);
    await repo.publish(created.id, member);
    const renamed = await repo.patch(created.id, EventPatch.parse({ version: 3, name: 'Renamed', description: 'Doors at 19:00.' }), member);
    expect(renamed).toMatchObject({ status: 'published', version: 4, name: 'Renamed', description: 'Doors at 19:00.' });
    await expect(repo.patch(created.id, EventPatch.parse({ version: 4, seatMap: whole.seatMap }), member)).rejects.toBeInstanceOf(NotDraftError);
    const results = await Promise.allSettled(
      Array.from({ length: 10 }, (_, i) => repo.patch(created.id, EventPatch.parse({ version: 4, name: `Name ${i}` }), member)),
    );
    expect(results.filter((r) => r.status === 'fulfilled')).toHaveLength(1);
    const lost = results.filter((r): r is PromiseRejectedResult => r.status === 'rejected');
    expect(lost.every((r) => r.reason instanceof VersionConflictError)).toBe(true);
    expect(await repo.getMine(created.id, member)).toMatchObject({ status: 'published', version: 5 });
  });

  it('an event stored before slice d, with no version, reads as 1 and patches from 1', async () => {
    const created = await repo.create(details(), member);
    await db.collection('events').updateOne({ _id: created.id as never }, { $unset: { version: '' } });
    expect((await repo.getMine(created.id, member))?.version).toBe(1);
    expect(await repo.patch(created.id, EventPatch.parse({ version: 1, name: 'Old' }), member)).toMatchObject({ version: 2, name: 'Old' });
  });
});
