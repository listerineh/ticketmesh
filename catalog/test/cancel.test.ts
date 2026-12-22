import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { Ajv2020 } from 'ajv/dist/2020.js';
import addFormats from 'ajv-formats';
import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import { buildApp, type App } from '../src/app.js';
import { EVENT_CANCELLED_SUBJECT } from '../src/events.js';
import { MemoryEventsRepo } from '../src/repo.js';
import { eventInput } from './fixtures.js';

// C23 (F6 slice c): an admin cancels an event for good. The status, the audit row and the message
// for inventory and orders go together; the public page says it was cancelled, and no list has it.
const contracts = fileURLToPath(new URL('../../contracts/', import.meta.url));
const ajv = new Ajv2020({ allErrors: true, strict: true });
addFormats.default(ajv);
const schema = (path: string) => ajv.compile(JSON.parse(readFileSync(`${contracts}${path}`, 'utf8')));
const adminEvent = schema('http/admin.event.v1.schema.json');
const publicEvent = schema('http/catalog.event.v1.schema.json');
const auditPage = schema('http/admin.audit-page.v2.schema.json');
const cancelled = schema('events/catalog.event.cancelled.v1.schema.json');

const BIZ = 'c0000000-0000-4000-8000-00000000000a';
const ADMIN_ID = 'b0000000-0000-4000-8000-000000000003';
const member = { 'x-user-id': 'org-a', 'x-user-roles': 'business', 'x-business-id': BIZ };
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

async function draft(slug: string): Promise<string> {
  const res = await ctx.app.inject({ method: 'POST', url: '/v1/events', headers: member, payload: eventInput({ slug, name: `Show ${slug}` }) });
  return (res.json() as { id: string }).id;
}
const publish = (id: string) => ctx.app.inject({ method: 'POST', url: `/v1/events/${id}/publish`, headers: member });
async function published(slug: string): Promise<string> {
  const id = await draft(slug);
  expect((await publish(id)).statusCode).toBe(200);
  return id;
}
const act = (action: 'cancel' | 'unpublish', id: string, payload: unknown = { reason: 'The artist is ill.' }, headers: Record<string, string> = admin) =>
  ctx.app.inject({ method: 'POST', url: `/v1/admin/events/${id}/${action}`, headers, payload: payload as object });
const messages = () => repo.outbox.filter((m) => m.subject === EVENT_CANCELLED_SUBJECT);

describe('POST /v1/admin/events/:id/cancel (C23)', () => {
  it('cancels the event, writes the audit row and the message together', async () => {
    const id = await published('off');
    const res = await act('cancel', id, { reason: '  The artist is ill.  ' });
    expect(res.statusCode).toBe(200);
    const ev = res.json() as Record<string, unknown>;
    expect(adminEvent(ev), JSON.stringify(adminEvent.errors)).toBe(true);
    expect(ev).toMatchObject({ status: 'cancelled', version: 3, businessId: BIZ, cancellation: { reason: 'The artist is ill.' } });

    const audit = await ctx.app.inject({ url: `/v1/admin/audit?event=${id}`, headers: admin });
    expect(auditPage(audit.json()), JSON.stringify(auditPage.errors)).toBe(true);
    expect(audit.json().items).toEqual([
      expect.objectContaining({
        actor: { id: ADMIN_ID, email: 'admin@sample.test' },
        action: 'event.cancelled',
        target: { kind: 'event', id, name: 'Show off', businessId: BIZ },
        reason: 'The artist is ill.',
      }),
    ]);

    expect(messages()).toHaveLength(1);
    const payload = messages()[0]!.payload;
    expect(cancelled(payload), JSON.stringify(cancelled.errors)).toBe(true);
    expect(payload).toMatchObject({ subject: id, data: { eventId: id, businessId: BIZ, version: 3, reason: 'The artist is ill.' } });
  });

  it('is final and idempotent: the first reason stays, no second message, no publish, edit or unpublish', async () => {
    const id = await published('final');
    const first = (await act('cancel', id, { reason: 'first' })).json();
    const again = await act('cancel', id, { reason: 'second' });
    expect(again.statusCode).toBe(200);
    expect(again.json()).toEqual(first);
    expect(repo.audit).toHaveLength(1);
    expect(messages()).toHaveLength(1);

    expect((await publish(id)).statusCode).toBe(409);
    const edit = await ctx.app.inject({ method: 'PATCH', url: `/v1/events/${id}`, headers: member, payload: { version: 3, name: 'New name' } });
    expect(edit.statusCode).toBe(409);
    expect(edit.json().error.code).toBe('event_not_draft');
    expect((await act('unpublish', id)).json().error.code).toBe('event_not_published');
  });

  it('takes an event that was unpublished, never a draft that was not on sale', async () => {
    const never = await draft('never');
    const refused = await act('cancel', never);
    expect(refused.statusCode).toBe(409);
    expect(refused.json().error.code).toBe('event_not_cancellable');
    expect(repo.audit).toHaveLength(0);
    expect(messages()).toHaveLength(0);

    const id = await published('was-on-sale');
    await act('unpublish', id);
    expect((await act('cancel', id)).json()).toMatchObject({ status: 'cancelled', version: 4 });
  });

  it('leaves every public list, and its page answers 200 with the reason', async () => {
    const id = await published('gone');
    const kept = await published('kept');
    await act('cancel', id);
    for (const url of [`/v1/events/${id}`, '/v1/events/slug/gone']) {
      const res = await ctx.app.inject({ url });
      expect(res.statusCode).toBe(200);
      expect(publicEvent(res.json()), JSON.stringify(publicEvent.errors)).toBe(true);
      expect(res.json()).toMatchObject({ status: 'cancelled', cancellation: { at: expect.any(String), reason: 'The artist is ill.' } });
      expect(res.json()).not.toHaveProperty('businessId');
    }
    for (const query of ['', '?status=published'])
      expect((await ctx.app.inject({ url: `/v1/events${query}` })).json().items.map((e: { id: string }) => e.id)).toEqual([kept]);
    expect((await ctx.app.inject({ url: '/v1/events?status=cancelled' })).json()).toEqual({ items: [], nextCursor: null });
    expect((await ctx.app.inject({ url: '/v1/events/cities' })).json().items).toEqual([expect.objectContaining({ events: 1 })]);
    // Its business and the admins still list it.
    expect((await ctx.app.inject({ url: '/v1/admin/events?status=cancelled', headers: admin })).json().items).toHaveLength(1);
    expect((await ctx.app.inject({ url: `/v1/business/events/${id}`, headers: member })).json()).toMatchObject({ status: 'cancelled' });
  });

  it('wants a reason of 1 to 500 characters, a known event, and an admin', async () => {
    const id = await published('guarded');
    for (const payload of [{}, { reason: '   ' }, { reason: 'x'.repeat(501) }, { reason: 'ok', extra: 1 }]) {
      const res = await act('cancel', id, payload);
      expect(res.statusCode, JSON.stringify(payload)).toBe(400);
      expect(res.json().error.code).toBe('validation_failed');
    }
    expect((await act('cancel', 'e0000000-0000-4000-8000-0000000000ff')).statusCode).toBe(404);
    expect((await act('cancel', id, undefined, {})).statusCode).toBe(401);
    expect((await act('cancel', id, undefined, member)).statusCode).toBe(403);
    expect(repo.audit).toHaveLength(0);
  });
});
