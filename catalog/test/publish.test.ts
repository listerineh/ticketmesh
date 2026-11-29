import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import { buildApp, type App } from '../src/app.js';
import { MemoryEventsRepo } from '../src/repo.js';
import { eventInput } from './fixtures.js';

const org = { 'x-user-id': 'org-1' };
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

    const again = await ctx.app.inject({ method: 'POST', url: `/v1/events/${id}/publish`, headers: org });
    expect(again.statusCode).toBe(409);
    expect(repo.outbox).toHaveLength(1);
  });

  it('only the creating organizer can publish', async () => {
    const id = await createDraft();
    const res = await ctx.app.inject({ method: 'POST', url: `/v1/events/${id}/publish`, headers: { 'x-user-id': 'org-2' } });
    expect(res.statusCode).toBe(403);
    expect(repo.outbox).toHaveLength(0);
  });

  it('404 for an unknown event, 401 without identity', async () => {
    expect((await ctx.app.inject({ method: 'POST', url: '/v1/events/nope/publish', headers: org })).statusCode).toBe(404);
    expect((await ctx.app.inject({ method: 'POST', url: '/v1/events/nope/publish' })).statusCode).toBe(401);
  });
});
