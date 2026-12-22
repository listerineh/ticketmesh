import { randomUUID } from 'node:crypto';
import { MongoClient, type Db } from 'mongodb';
import { afterAll, beforeAll, describe, expect, it } from 'vitest';
import { MongoNotificationStore } from '../src/store.js';
import { notification } from './fakes.js';

// Needs MONGO_TEST_URL. `make test-notifier-it` and CI start a MongoDB.
const url = process.env.MONGO_TEST_URL;

describe.skipIf(!url)('notification store (integration)', () => {
  let client: MongoClient;
  let db: Db;
  let store: MongoNotificationStore;

  beforeAll(async () => {
    client = new MongoClient(url!, { retryWrites: false, serverSelectionTimeoutMS: 5_000 });
    await client.connect();
    db = client.db(`notifier_it_${randomUUID().slice(0, 8)}`);
    store = new MongoNotificationStore(db);
    await store.ensureIndexes();
    await store.ensureIndexes(); // idempotent
  });

  afterAll(async () => {
    await db?.dropDatabase();
    await client?.close();
  });

  it('20 concurrent deliveries of one event record exactly one notification', async () => {
    const n = notification({ id: randomUUID() });
    const results = await Promise.all(Array.from({ length: 20 }, () => store.record(n)));
    expect(results.filter(Boolean)).toHaveLength(1);
    expect(await store.notifications.countDocuments({ _id: n.id })).toBe(1);
  });

  it('history is per buyer, newest first, limited', async () => {
    const buyer = `b-${randomUUID().slice(0, 8)}`;
    for (const [i, day] of ['01', '03', '02'].entries()) {
      await store.record(notification({ id: randomUUID(), buyerId: buyer, at: `2027-01-${day}T00:00:00Z`, orderId: randomUUID(), kind: i === 0 ? 'paid' : 'cancelled' }));
    }
    await store.record(notification({ id: randomUUID(), buyerId: 'someone-else' }));
    const items = await store.list(buyer, 2);
    expect(items.map((x) => x.at)).toEqual(['2027-01-03T00:00:00.000Z', '2027-01-02T00:00:00.000Z']);
    expect(items.every((x) => x.buyerId === buyer)).toBe(true);
  });

  it('keeps why an order was refunded, with or without a message (C25)', async () => {
    const buyer = `b-${randomUUID().slice(0, 8)}`;
    const refunds = [{ cause: 'hold_lapsed', message: null }, { cause: 'event_cancelled', message: 'The artist is ill.' }] as const;
    for (const [i, refund] of refunds.entries())
      await store.record(notification({ id: randomUUID(), buyerId: buyer, kind: 'refunded', at: `2027-01-0${i + 1}T00:00:00Z`, refund }));
    expect((await store.list(buyer, 10)).map((n) => n.refund)).toEqual([refunds[1], refunds[0]]);
  });

  it('a ticket is redeemed once, even by 20 concurrent upgrades', async () => {
    const ticket = await store.issueTicket('buyer-1', 30_000);
    const results = await Promise.all(Array.from({ length: 20 }, () => store.redeemTicket(ticket)));
    expect(results.filter((r) => r === 'buyer-1')).toHaveLength(1);
    expect(await store.redeemTicket(ticket)).toBeNull();
  });

  it('an expired ticket is refused even before the TTL monitor deletes it', async () => {
    const ticket = await store.issueTicket('buyer-1', 1_000, new Date(Date.now() - 60_000));
    expect(await store.redeemTicket(ticket)).toBeNull();
  });

  it('only the hash of a ticket is stored', async () => {
    const ticket = await store.issueTicket('buyer-2', 30_000);
    expect(await store.tickets.countDocuments({ _id: ticket })).toBe(0);
    expect(await store.tickets.countDocuments({ buyerId: 'buyer-2' })).toBe(1);
  });
});
