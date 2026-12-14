import { beforeEach, describe, expect, it } from 'vitest';
import { type Caller, type Coordinates, NotDraftError } from '../src/domain.js';
import type { EventsRepo } from '../src/repo.js';
import { eventInput } from './fixtures.js';

/**
 * Lists by city (C12) and the cities on sale (C13), the same cases for both repos: the memory
 * one in the unit tests, MongoDB in the integration tests.
 */
export function discoveryCases(name: string, fresh: () => Promise<EventsRepo>) {
  describe(`${name}: lists by city (C12, C13)`, () => {
    const member: Caller = { userId: 'org-1', businessId: 'biz-1' };
    const NOW = new Date('2026-12-11T12:00:00Z');
    let repo: EventsRepo;
    let n = 0;

    async function published(city: string, startsAt: string, coordinates?: Coordinates) {
      const venue = { name: 'Hall', city, ...(coordinates ? { coordinates } : {}) };
      const ev = await repo.create(eventInput({ slug: `show-${++n}`, startsAt, venue }), member);
      return (await repo.publish(ev.id, member)).id;
    }
    const ids = async (q: Parameters<EventsRepo['list']>[0], now = NOW) => (await repo.list(q, now)).items.map((e) => e.id);

    beforeEach(async () => {
      repo = await fresh();
    });

    it('lists upcoming events soonest first and leaves out one that started more than 3 hours ago', async () => {
      const later = await published('Quito', '2027-02-01T20:00:00Z');
      const sooner = await published('Cuenca', '2027-01-01T20:00:00Z');
      const past = await published('Quito', '2026-06-01T20:00:00Z');
      expect(await ids({ limit: 20 })).toEqual([sooner, later]);
      expect(await ids({ limit: 20 })).not.toContain(past);
      // Still open by id: a buyer may come back to it.
      expect((await repo.get(past))?.status).toBe('published');
    });

    it('keeps an event for 3 hours after it starts', async () => {
      const id = await published('Quito', '2027-01-01T20:00:00Z');
      expect(await ids({ limit: 20 }, new Date('2027-01-01T22:54:00Z'))).toEqual([id]);
      expect(await ids({ limit: 20 }, new Date('2027-01-01T23:06:00Z'))).toEqual([]);
    });

    it('takes an explicit `from` instead of the window', async () => {
      await published('Quito', '2027-01-01T20:00:00Z');
      const feb = await published('Quito', '2027-02-01T20:00:00Z');
      expect(await ids({ limit: 20, from: '2027-01-15T00:00:00Z' })).toEqual([feb]);
    });

    it('lists one city by its key, whatever the spelling, and never a draft', async () => {
      const a = await published('Bogotá', '2027-01-01T20:00:00Z');
      const b = await published('  BOGOTA ', '2027-01-02T20:00:00Z');
      await published('Lima', '2027-01-03T20:00:00Z');
      await repo.create(eventInput({ slug: 'a-draft', startsAt: '2027-01-04T20:00:00Z', venue: { name: 'Hall', city: 'Bogota' } }), member);
      expect(await ids({ limit: 20, city: 'bogota' })).toEqual([a, b]);
      expect(await ids({ limit: 20, city: 'BOGOTÁ' })).toEqual([a, b]);
      expect(await ids({ limit: 20, city: 'Quito' })).toEqual([]);
    });

    it('pages one city with the cursor, neither repeating nor skipping', async () => {
      const quito = [];
      for (let d = 1; d <= 5; d++) {
        quito.push(await published('Quito', `2027-01-0${d}T20:00:00Z`));
        await published('Lima', `2027-01-0${d}T21:00:00Z`);
      }
      const seen: string[] = [];
      let cursor: string | undefined;
      do {
        const page = await repo.list({ limit: 2, city: 'quito', cursor }, NOW);
        seen.push(...page.items.map((e) => e.id));
        cursor = page.nextCursor ?? undefined;
      } while (cursor);
      expect(seen).toEqual(quito);
    });

    it('a city follows its event when a patch moves it', async () => {
      const ev = await repo.create(eventInput({ slug: 'moving', startsAt: '2027-01-01T20:00:00Z', venue: { name: 'Hall', city: 'Quito' } }), member);
      await repo.patch(ev.id, { version: 1, venue: { name: 'Hall', city: 'Cuenca' } }, member);
      await repo.publish(ev.id, member);
      expect(await ids({ limit: 20, city: 'cuenca' })).toEqual([ev.id]);
      expect(await ids({ limit: 20, city: 'quito' })).toEqual([]);
    });

    it('counts upcoming published events per city, most first, named as the soonest writes it', async () => {
      await published('quito', '2027-01-01T20:00:00Z');
      await published('Quito', '2027-01-05T20:00:00Z');
      await published('Cuenca', '2027-01-02T20:00:00Z');
      await published('Ambato', '2027-01-03T20:00:00Z');
      await published('Loja', '2026-06-01T20:00:00Z');
      await repo.create(eventInput({ slug: 'draft-city', venue: { name: 'Hall', city: 'Manta' } }), member);
      expect((await repo.cities(NOW)).items).toEqual([
        { key: 'quito', name: 'quito', events: 2 },
        { key: 'ambato', name: 'Ambato', events: 1 },
        { key: 'cuenca', name: 'Cuenca', events: 1 },
      ]);
    });

    it('a pin travels with its event, and is locked once published (C15)', async () => {
      const pin = { lat: -0.21289, lng: -78.49428 };
      const ev = await repo.create(eventInput({ slug: 'pinned', startsAt: '2027-01-01T20:00:00Z', venue: { name: 'Hall', city: 'Quito' } }), member);
      expect(ev.venue).not.toHaveProperty('coordinates');
      const moved = await repo.patch(ev.id, { version: 1, venue: { name: 'Hall', city: 'Quito', coordinates: pin } }, member);
      expect(moved.venue).toEqual({ name: 'Hall', city: 'Quito', coordinates: pin });
      await repo.publish(ev.id, member);
      expect((await repo.get(ev.id))?.venue?.coordinates).toEqual(pin);
      expect((await repo.list({ limit: 20, city: 'quito' }, NOW)).items[0]?.venue?.coordinates).toEqual(pin);
      await expect(repo.patch(ev.id, { version: 3, venue: { name: 'Hall', city: 'Quito', coordinates: { lat: 0, lng: 0 } } }, member)).rejects.toBeInstanceOf(
        NotDraftError,
      );
      expect((await repo.get(ev.id))?.venue?.coordinates).toEqual(pin);
    });

    it('a draft’s venue patched without a pin loses it; its GeoJSON copy is never shown', async () => {
      const ev = await repo.create(
        eventInput({ slug: 'unpinned', startsAt: '2027-01-01T20:00:00Z', venue: { name: 'Hall', city: 'Quito', coordinates: { lat: -0.2, lng: -78.5 } } }),
        member,
      );
      expect(ev).not.toHaveProperty('location');
      const read = await repo.patch(ev.id, { version: 1, venue: { name: 'Hall', city: 'Quito' } }, member);
      expect(read.venue).not.toHaveProperty('coordinates');
      expect(await repo.getMine(ev.id, member)).not.toHaveProperty('location');
      // A patch that leaves the venue alone keeps the pin it has.
      const pinned = await repo.create(
        eventInput({ slug: 'kept', startsAt: '2027-01-01T20:00:00Z', venue: { name: 'Hall', city: 'Quito', coordinates: { lat: -0.2, lng: -78.5 } } }),
        member,
      );
      expect((await repo.patch(pinned.id, { version: 1, name: 'Renamed' }, member)).venue?.coordinates).toEqual({ lat: -0.2, lng: -78.5 });
    });

    it('centres a city on the mean of its events’ pins, to 5 decimals, leaving out the unpinned (C15)', async () => {
      await published('Quito', '2027-01-01T20:00:00Z', { lat: -0.1, lng: -78.4 });
      await published('Quito', '2027-01-02T20:00:00Z', { lat: -0.200004, lng: -78.5 });
      await published('Quito', '2027-01-03T20:00:00Z');
      await published('Cuenca', '2027-01-04T20:00:00Z');
      await published('Loja', '2026-06-01T20:00:00Z', { lat: -4, lng: -79.2 });
      expect((await repo.cities(NOW)).items).toEqual([
        { key: 'quito', name: 'Quito', events: 3, center: { lat: -0.15, lng: -78.45 } },
        { key: 'cuenca', name: 'Cuenca', events: 1 },
      ]);
    });

    it('the city key is stored, never shown', async () => {
      const id = await published('Quito', '2027-01-01T20:00:00Z');
      const ev = await repo.get(id);
      expect(ev).not.toHaveProperty('cityKey');
      expect((await repo.list({ limit: 1 }, NOW)).items[0]).not.toHaveProperty('cityKey');
    });
  });
}
