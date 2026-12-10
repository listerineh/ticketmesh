import { randomUUID } from 'node:crypto';
import { MongoClient, type Db } from 'mongodb';
import { afterAll, beforeAll, describe, expect, it } from 'vitest';
import { ConflictError } from '../src/domain.js';
import { MongoOutboxStore, Relay, newOutboxDoc, type OutboxMessage } from '../src/outbox.js';
import { MongoEventsRepo } from '../src/repo.js';
import { eventInput } from './fixtures.js';

const member = { userId: 'org-1', businessId: 'biz-1' };
const otherBusiness = { userId: 'org-2', businessId: 'biz-2' };

// Needs a MongoDB replica set (transactions). `make test-catalog-it` and CI
// start a single-node one.
const url = process.env.MONGO_TEST_URL;
const quiet = { info: () => {}, warn: () => {}, error: () => {} };

describe.skipIf(!url)('outbox (integration)', () => {
  let client: MongoClient;
  let db: Db;
  let repo: MongoEventsRepo;
  let store: MongoOutboxStore;

  beforeAll(async () => {
    client = new MongoClient(url!, { retryWrites: false, serverSelectionTimeoutMS: 5_000 });
    await client.connect();
    db = client.db(`catalog_outbox_it_${randomUUID().slice(0, 8)}`);
    repo = new MongoEventsRepo(db, client);
    await repo.ensureIndexes();
    store = new MongoOutboxStore(db);
    await store.ensureIndexes();
  });

  afterAll(async () => {
    await db?.dropDatabase();
    await client?.close();
  });

  it('publish flips the status and writes exactly one outbox message, atomically', async () => {
    const ev = await repo.create(eventInput({ slug: `atomic-${randomUUID().slice(0, 6)}` }), member);
    await repo.publish(ev.id, member, '00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01');

    expect((await repo.get(ev.id))?.status).toBe('published');
    const rows = await store.collection.find({ 'payload.subject': ev.id }).toArray();
    expect(rows).toHaveLength(1);
    expect(rows[0]?.status).toBe('pending');
    expect(rows[0]?.traceparent).toMatch(/^00-4bf92f35/);
  });

  it('a failed publish (not the owner) leaves no outbox message behind', async () => {
    const ev = await repo.create(eventInput({ slug: `owner-${randomUUID().slice(0, 6)}` }), member);
    await expect(repo.publish(ev.id, otherBusiness)).rejects.toThrow('only a member of the business');
    expect(await store.collection.countDocuments({ 'payload.subject': ev.id })).toBe(0);
    expect((await repo.get(ev.id))?.status).toBe('draft');
  });

  it('5 concurrent publishes of one event: 1 succeeds, 4 conflict, 1 outbox message', async () => {
    const ev = await repo.create(eventInput({ slug: `race-${randomUUID().slice(0, 6)}` }), member);
    const results = await Promise.allSettled(Array.from({ length: 5 }, () => repo.publish(ev.id, member)));
    expect(results.filter((r) => r.status === 'fulfilled')).toHaveLength(1);
    const rejected = results.filter((r): r is PromiseRejectedResult => r.status === 'rejected');
    expect(rejected.every((r) => r.reason instanceof ConflictError)).toBe(true);
    expect(await store.collection.countDocuments({ 'payload.subject': ev.id })).toBe(1);
  });

  it('two relays draining 40 messages publish each exactly once', async () => {
    await store.collection.deleteMany({});
    const now = new Date();
    await store.collection.insertMany(
      Array.from({ length: 40 }, (_, i) => newOutboxDoc('catalog.event.published', `m-${String(i).padStart(2, '0')}`, { i }, undefined, new Date(now.getTime() + i))),
    );
    const seen: string[] = [];
    const publisher = { publish: async (m: OutboxMessage) => { seen.push(m.id); await new Promise((r) => setTimeout(r, 1)); return { duplicate: false }; } };
    const a = new Relay({ store, publisher, batchSize: 7, logger: quiet });
    const b = new Relay({ store, publisher, batchSize: 7, logger: quiet });
    for (;;) {
      const [x, y] = await Promise.all([a.runOnce(), b.runOnce()]);
      if (x + y === 0) break;
    }
    expect(seen).toHaveLength(40);
    expect(new Set(seen).size).toBe(40);
    expect(await store.collection.countDocuments({ status: 'sent' })).toBe(40);
  });

  it('an expired lease is claimed again (crash before markSent)', async () => {
    await store.collection.deleteMany({});
    await store.collection.insertOne(newOutboxDoc('catalog.event.published', 'crashy', {}, undefined, new Date()));
    const t0 = new Date();
    const first = await store.claim('relay-a', 10, 1_000, t0);
    expect(first.map((m) => m.id)).toEqual(['crashy']);
    expect(await store.claim('relay-b', 10, 1_000, new Date(t0.getTime() + 500))).toHaveLength(0); // still leased
    const again = await store.claim('relay-b', 10, 1_000, new Date(t0.getTime() + 1_500)); // lease expired
    expect(again.map((m) => m.id)).toEqual(['crashy']);
  });
});
