import { randomUUID } from 'node:crypto';
import { MongoClient, type Db } from 'mongodb';
import { afterAll, beforeAll, describe, expect, it } from 'vitest';
import { ConflictError, NotFoundError } from '../src/domain.js';
import { MongoVenuesRepo, VenueCreate, VenueUpdate } from '../src/venues.js';
import { venueInput } from './fixtures.js';

// Runs against a real MongoDB, like repo.integration.test.ts (MONGO_TEST_URL).
const url = process.env.MONGO_TEST_URL;
const input = (over: Record<string, unknown> = {}) => VenueCreate.parse(venueInput(over));
const update = (version: number, over: Record<string, unknown> = {}) => VenueUpdate.parse({ ...venueInput(over), version });

describe.skipIf(!url)('MongoVenuesRepo (integration)', () => {
  let client: MongoClient;
  let db: Db;
  let repo: MongoVenuesRepo;

  beforeAll(async () => {
    client = new MongoClient(url!, { retryWrites: false, serverSelectionTimeoutMS: 5_000 });
    await client.connect();
    db = client.db(`catalog_venues_it_${randomUUID().slice(0, 8)}`);
    repo = new MongoVenuesRepo(db);
    await repo.ensureIndexes();
  });

  afterAll(async () => {
    await db?.dropDatabase();
    await client?.close();
  });

  it('round-trips a venue with BSON dates; the business is stored, never shown', async () => {
    const created = await repo.create(input(), 'biz-1');
    expect(await repo.get(created.id, 'biz-1')).toEqual(created);
    expect(await repo.get(created.id, 'biz-2')).toBeNull();
    const raw = await db.collection('venues').findOne({ _id: created.id as never });
    expect(raw?.updatedAt).toBeInstanceOf(Date);
    expect(raw?.businessId).toBe('biz-1');
    expect(created).not.toHaveProperty('businessId');
  });

  it('two saves of one version at once: exactly one wins, the other is a conflict', async () => {
    const venue = await repo.create(input(), 'biz-1');
    const results = await Promise.allSettled(
      Array.from({ length: 10 }, (_, i) => repo.put(venue.id, update(1, { name: `Tab ${i}` }), 'biz-1')),
    );
    const won = results.filter((r) => r.status === 'fulfilled');
    const lost = results.filter((r) => r.status === 'rejected');
    expect(won).toHaveLength(1);
    expect(lost.every((r) => r.status === 'rejected' && r.reason instanceof ConflictError)).toBe(true);
    expect((await repo.get(venue.id, 'biz-1'))?.version).toBe(2);
  });

  it('another business cannot save my venue; a save without coordinates removes them', async () => {
    const venue = await repo.create(input(), 'biz-1');
    await expect(repo.put(venue.id, update(1), 'biz-2')).rejects.toBeInstanceOf(NotFoundError);
    const { coordinates: _, ...rest } = venueInput();
    const saved = await repo.put(venue.id, VenueUpdate.parse({ ...rest, version: 1 }), 'biz-1');
    expect(saved).not.toHaveProperty('coordinates');
    expect(await repo.get(venue.id, 'biz-1')).toEqual(saved);
  });

  it('lists the last changed first across pages, only the business’s', async () => {
    const own = [];
    for (let i = 0; i < 3; i++) own.push(await repo.create(input({ name: `L${i}` }), 'biz-list'));
    await repo.create(input(), 'biz-other');
    await repo.put(own[0]!.id, update(1), 'biz-list');
    const one = await repo.list('biz-list', { limit: 2 });
    expect(one.items.map((v) => v.id)).toEqual([own[0]!.id, own[2]!.id]);
    const two = await repo.list('biz-list', { limit: 2, cursor: one.nextCursor! });
    expect(two.items.map((v) => v.id)).toEqual([own[1]!.id]);
    expect(two.nextCursor).toBeNull();
  });
});
