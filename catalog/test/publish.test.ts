import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import { buildApp, type App } from '../src/app.js';
import { MemoryEventsRepo } from '../src/repo.js';
import { eventInput } from './fixtures.js';

const org = { 'x-user-id': 'org-1', 'x-business-id': 'biz-1' };
let repo: MemoryEventsRepo;
let ctx: App;
let woken: number;

beforeEach(() => {
  repo = new MemoryEventsRepo();
  woken = 0;
  ctx = buildApp({ repo, ping: async () => {}, onPublished: () => { woken++; } });
});
afterEach(async () => { await ctx.app.close(); });

async function createDraft(): Promise<string> {
  const res = await ctx.app.inject({ method: 'POST', url: '/v1/events', headers: org, payload: eventInput() });
  return res.json().id as string;
}

describe('POST /v1/events/:id/publish', () => {
  it('publishes a draft once, queues one outbox message and wakes the relay', async () => {
    const id = await createDraft();
    const res = await ctx.app.inject({ method: 'POST', url: `/v1/events/${id}/publish`, headers: org });
    expect(res.statusCode).toBe(200);
    expect(res.json().status).toBe('published');
    expect(repo.outbox).toHaveLength(1);
    expect(repo.outbox[0]?.subject).toBe('catalog.event.published');
    expect(woken).toBe(1);
    // The event names its business, so promotions can check codes against it (ADR 0013).
    expect((repo.outbox[0]?.payload as { data: { businessId?: string } }).data.businessId).toBe('biz-1');

    const again = await ctx.app.inject({ method: 'POST', url: `/v1/events/${id}/publish`, headers: org });
    expect(again.statusCode).toBe(409);
    expect(repo.outbox).toHaveLength(1);
  });

  it('another business cannot publish it; another member of the same business can', async () => {
    const id = await createDraft();
    const other = { 'x-user-id': 'org-2', 'x-business-id': 'biz-2' };
    const res = await ctx.app.inject({ method: 'POST', url: `/v1/events/${id}/publish`, headers: other });
    expect(res.statusCode).toBe(403);
    expect(res.json().error.message).toMatch(/business that owns the event/);
    // Without a business, the creator alone is not enough either: the event is the business's.
    const noBusiness = await ctx.app.inject({ method: 'POST', url: `/v1/events/${id}/publish`, headers: { 'x-user-id': 'org-1' } });
    expect(noBusiness.statusCode).toBe(403);
    expect(repo.outbox).toHaveLength(0);

    const colleague = { 'x-user-id': 'org-3', 'x-business-id': 'biz-1' };
    expect((await ctx.app.inject({ method: 'POST', url: `/v1/events/${id}/publish`, headers: colleague })).statusCode).toBe(200);
  });

  it('creating needs a business, and the business never shows in the answer', async () => {
    const noBusiness = await ctx.app.inject({ method: 'POST', url: '/v1/events', headers: { 'x-user-id': 'org-1' }, payload: eventInput() });
    expect(noBusiness.statusCode).toBe(403);
    const created = await ctx.app.inject({ method: 'POST', url: '/v1/events', headers: org, payload: eventInput() });
    expect(created.statusCode).toBe(201);
    expect(created.json()).not.toHaveProperty('businessId');
    const read = await ctx.app.inject({ method: 'GET', url: `/v1/events/${created.json().id}` });
    expect(read.json()).not.toHaveProperty('businessId');
  });

  it('404 for an unknown event, 401 without identity', async () => {
    expect((await ctx.app.inject({ method: 'POST', url: '/v1/events/nope/publish', headers: org })).statusCode).toBe(404);
    expect((await ctx.app.inject({ method: 'POST', url: '/v1/events/nope/publish' })).statusCode).toBe(401);
  });
});
