import { randomUUID } from 'node:crypto';
import { MongoClient, type Db } from 'mongodb';
import { afterAll, beforeAll, describe, expect, it } from 'vitest';
import { ConflictError } from '../src/domain.js';
import { MongoEventsRepo } from '../src/repo.js';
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

  it('enforces unique slugs with the index, even under concurrency', async () => {
    const results = await Promise.allSettled(Array.from({ length: 10 }, () => repo.create(eventInput({ slug: 'race' }), member)));
    expect(results.filter((r) => r.status === 'fulfilled')).toHaveLength(1);
    const rejected = results.filter((r): r is PromiseRejectedResult => r.status === 'rejected');
    expect(rejected).toHaveLength(9);
    expect(rejected.every((r) => r.reason instanceof ConflictError)).toBe(true);
  });

  it('pages by (startsAt, id) including ties on startsAt', async () => {
    const tie = '2030-01-01T00:00:00Z';
    for (let i = 0; i < 5; i++) await repo.create(eventInput({ slug: `tie-${i}`, startsAt: tie }), member);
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
    const page = await repo.list({ status: 'published', limit: 10 });
    expect(page.items).toEqual([]);
    const plan = await db.collection('events').find({ status: 'draft' }).sort({ startsAt: 1, _id: 1 }).explain();
    expect(JSON.stringify(plan)).toContain('status_startsAt');
  });
});
