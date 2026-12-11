import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import { buildApp, type App } from '../src/app.js';
import { MemoryEventsRepo } from '../src/repo.js';
import { eventInputV2 } from './fixtures.js';

// C11, F3 slice d: a draft starts with its details only; PATCH fills it in at the version it was
// read at; publishing names what is still missing. Another business gets 404, never 403.
const member = { 'x-user-id': 'org-1', 'x-business-id': 'biz-1' };
const colleague = { 'x-user-id': 'org-3', 'x-business-id': 'biz-1' };
const rival = { 'x-user-id': 'org-2', 'x-business-id': 'biz-2' };

const details = { slug: 'noche-de-cumbia-4k2p', name: 'Noche de cumbia', startsAt: '2027-02-13T20:00:00-05:00', currency: 'USD' };
const whole = eventInputV2();

let ctx: App;
beforeEach(() => {
  ctx = buildApp({ repo: new MemoryEventsRepo(), ping: async () => {} });
});
afterEach(async () => ctx.app.close());

async function draft(over: Record<string, unknown> = {}) {
  const res = await ctx.app.inject({ method: 'POST', url: '/v1/events', headers: member, payload: { ...details, ...over } });
  expect(res.statusCode).toBe(201);
  return res.json() as { id: string; version: number };
}
const patch = (id: string, payload: Record<string, unknown>, headers: Record<string, string> = member) =>
  ctx.app.inject({ method: 'PATCH', url: `/v1/events/${id}`, headers, payload });
const read = (id: string, headers: Record<string, string> = member) =>
  ctx.app.inject({ url: `/v1/business/events/${id}`, headers });
const publish = (id: string) => ctx.app.inject({ method: 'POST', url: `/v1/events/${id}/publish`, headers: member });

describe('drafts (C11, F3 slice d)', () => {
  it('a draft holds only its details, at version 1, with no capacity; a colleague reads it', async () => {
    const created = await draft({ description: 'Two bands.' });
    expect(created).toMatchObject({ status: 'draft', version: 1, capacity: 0, description: 'Two bands.', startsAt: '2027-02-14T01:00:00.000Z' });
    expect(created).not.toHaveProperty('seatMap');
    expect((await read(created.id, colleague)).json()).toEqual(created);
    expect((await ctx.app.inject({ url: `/v1/events/${created.id}` })).statusCode).toBe(404);
  });

  it('another business gets 404 reading or patching it, and nothing changes', async () => {
    const { id } = await draft();
    expect((await read(id, rival)).statusCode).toBe(404);
    const res = await patch(id, { version: 1, name: 'Mine now' }, rival);
    expect([res.statusCode, res.json().error.code]).toEqual([404, 'not_found']);
    expect((await read(id)).json()).toMatchObject({ name: 'Noche de cumbia', version: 1 });
  });

  it('a patch sets what it names, bumps the version, and null removes the description', async () => {
    const { id } = await draft({ description: 'Bring a coat.' });
    const one = await patch(id, { version: 1, venue: whole.venue, seatMap: whole.seatMap });
    expect(one.statusCode).toBe(200);
    expect(one.json()).toMatchObject({ version: 2, capacity: 142, name: 'Noche de cumbia', description: 'Bring a coat.' });
    const two = await patch(id, { version: 2, description: null, startsAt: '2027-02-15T20:00:00-05:00' });
    expect(two.json()).not.toHaveProperty('description');
    expect(two.json()).toMatchObject({ version: 3, startsAt: '2027-02-16T01:00:00.000Z', slug: details.slug });
  });

  it('a stale version is 409 version_conflict and changes nothing', async () => {
    const { id } = await draft();
    await patch(id, { version: 1, name: 'First' });
    const stale = await patch(id, { version: 1, name: 'Second' });
    expect([stale.statusCode, stale.json().error.code]).toEqual([409, 'version_conflict']);
    expect((await read(id)).json()).toMatchObject({ name: 'First', version: 2 });
  });

  it('refuses a slug, a currency, an unknown field, a bad layout or a long description in a patch', async () => {
    const { id } = await draft();
    for (const body of [
      { version: 1, slug: 'other' },
      { version: 1, currency: 'EUR' },
      { version: 1, colour: 'red' },
      { version: 1, description: 'x'.repeat(2001) },
      { version: 1, seatMap: { blocks: [{ kind: 'standing', id: 'a', name: 'A', capacity: 1 }, { kind: 'standing', id: 'a', name: 'B', capacity: 1 }] } },
      { name: 'no version' },
    ]) {
      const res = await patch(id, body);
      expect([res.statusCode, res.json().error.code], JSON.stringify(body)).toEqual([400, 'validation_failed']);
    }
  });

  it('publish names each missing part as 422 event_incomplete, then goes through', async () => {
    const { id } = await draft();
    const missing = async () => {
      const res = await publish(id);
      expect([res.statusCode, res.json().error.code]).toEqual([422, 'event_incomplete']);
      return res.json().error.details.missing as string[];
    };
    expect(await missing()).toEqual(['venue', 'seatMap', 'limits']);
    const unpriced = { blocks: [{ kind: 'standing', id: 'pista', name: 'Pista', capacity: 50 }] };
    await patch(id, { version: 1, venue: whole.venue, seatMap: unpriced });
    expect(await missing()).toEqual(['prices', 'limits']);
    await patch(id, { version: 2, seatMap: whole.seatMap });
    expect(await missing()).toEqual(['limits']);
    await patch(id, { version: 3, limits: { onePerAccount: true } });
    const res = await publish(id);
    expect(res.statusCode).toBe(200);
    expect(res.json()).toMatchObject({ status: 'published', version: 5 });
    expect((await ctx.app.inject({ url: `/v1/events/${id}` })).json()).toMatchObject({ status: 'published', capacity: 142 });
  });

  describe('once published (F3 slice e)', () => {
    async function published() {
      const created = await draft({ description: 'Two bands.', venue: whole.venue, seatMap: whole.seatMap, limits: whole.limits });
      const res = await publish(created.id);
      expect(res.statusCode).toBe(200);
      return res.json() as { id: string; slug: string; version: number };
    }

    it('its name, date and description still change, at its version, and the public page shows them', async () => {
      const ev = await published();
      const res = await patch(ev.id, { version: ev.version, name: 'Noche de cumbia II', startsAt: '2027-02-20T21:00:00-05:00', description: null });
      expect(res.statusCode).toBe(200);
      expect(res.json()).toMatchObject({ status: 'published', version: ev.version + 1, name: 'Noche de cumbia II', startsAt: '2027-02-21T02:00:00.000Z', capacity: 142 });
      expect(res.json()).not.toHaveProperty('description');
      const pub = await ctx.app.inject({ url: `/v1/events/slug/${ev.slug}` });
      expect(pub.json()).toMatchObject({ name: 'Noche de cumbia II', startsAt: '2027-02-21T02:00:00.000Z' });
    });

    it.each([
      ['the layout', { seatMap: whole.seatMap }],
      ['the venue', { venue: whole.venue }],
      ['the limits', { limits: { maxPerOrder: 2 } }],
      ['details with the layout', { name: 'Renamed', seatMap: whole.seatMap }],
    ])('%s is 409 event_not_draft, and nothing changes', async (_, fields) => {
      const ev = await published();
      const res = await patch(ev.id, { version: ev.version, ...fields });
      expect([res.statusCode, res.json().error.code]).toEqual([409, 'event_not_draft']);
      expect((await read(ev.id)).json()).toMatchObject({ name: 'Noche de cumbia', version: ev.version });
    });

    it('a stale version is 409 version_conflict', async () => {
      const ev = await published();
      const res = await patch(ev.id, { version: ev.version - 1, name: 'Late' });
      expect([res.statusCode, res.json().error.code]).toEqual([409, 'version_conflict']);
    });

    it('another business gets 404', async () => {
      const ev = await published();
      const res = await patch(ev.id, { version: ev.version, name: 'Mine now' }, rival);
      expect(res.statusCode).toBe(404);
    });
  });

  it('a caller without a business is refused before the body is read', async () => {
    const { id } = await draft();
    const res = await patch(id, { version: 1 }, { 'x-user-id': 'buyer-1' } as never);
    expect(res.statusCode).toBe(403);
    expect((await patch(id, { version: 1 }, {} as never)).statusCode).toBe(401);
  });
});
