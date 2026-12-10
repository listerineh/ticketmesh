import { describe, expect, it } from 'vitest';
import { buildApp } from '../src/app.js';
import { loadConfig } from '../src/config.js';
import type { OutboxMessage } from '../src/outbox.js';
import { PubSubPublisher, drain } from '../src/pubsub.js';
import { MemoryEventsRepo } from '../src/repo.js';
import { eventInput } from './fixtures.js';

const msg: OutboxMessage = {
  id: '5f0c2d3e-8a41-4b6f-9d2e-1c3b4a5d6e7f',
  subject: 'catalog.event.published',
  payload: { id: 'x', data: { ok: true } },
  traceparent: '00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01',
} as OutboxMessage;

function recordingFetch(answer: (url: string) => Response) {
  const calls: { url: string; init: RequestInit | undefined }[] = [];
  const fn = (async (input: string | URL | Request, init?: RequestInit) => {
    const url = String(input);
    calls.push({ url, init });
    return answer(url);
  }) as typeof fetch;
  return { fn, calls };
}

describe('Pub/Sub publisher', () => {
  it('publishes over REST with the metadata token, cached', async () => {
    const f = recordingFetch((url) =>
      url.includes('metadata.google.internal')
        ? Response.json({ access_token: 'tok-1', expires_in: 3600 })
        : Response.json({ messageIds: ['1'] }),
    );
    const pub = new PubSubPublisher('ticketmesh-prod', { fetchFn: f.fn });
    expect(await pub.publish(msg)).toEqual({ duplicate: false });
    await pub.publish(msg);

    expect(f.calls.filter((c) => c.url.includes('metadata')).length).toBe(1);
    const publishes = f.calls.filter((c) => c.url.startsWith('https://pubsub.googleapis.com'));
    expect(publishes.map((c) => c.url)).toEqual([
      'https://pubsub.googleapis.com/v1/projects/ticketmesh-prod/topics/catalog:publish',
      'https://pubsub.googleapis.com/v1/projects/ticketmesh-prod/topics/catalog:publish',
    ]);
    const init = publishes[0]!.init!;
    expect((init.headers as Record<string, string>).Authorization).toBe('Bearer tok-1');
    const body = JSON.parse(String(init.body)) as { messages: { data: string; attributes: Record<string, string> }[] };
    expect(JSON.parse(Buffer.from(body.messages[0]!.data, 'base64').toString())).toEqual(msg.payload);
    expect(body.messages[0]!.attributes).toEqual({ subject: msg.subject, outbox_id: msg.id, traceparent: msg.traceparent });
  });

  it('talks to the emulator without auth, and fails loudly', async () => {
    const ok = recordingFetch(() => Response.json({ messageIds: ['1'] }));
    await new PubSubPublisher('local', { emulatorHost: 'pubsub:8085', fetchFn: ok.fn }).publish(msg);
    expect(ok.calls[0]!.url).toBe('http://pubsub:8085/v1/projects/local/topics/catalog:publish');
    expect((ok.calls[0]!.init!.headers as Record<string, string>).Authorization).toBeUndefined();

    const down = recordingFetch(() => new Response('', { status: 503 }));
    await expect(new PubSubPublisher('p', { emulatorHost: 'e:1', fetchFn: down.fn }).publish(msg)).rejects.toThrow(/503/);
  });

  it('drain stops when the outbox is empty', async () => {
    const batches = [3, 2, 0, 9];
    expect(await drain(async () => batches.shift()!)).toBe(5);
    expect(batches).toEqual([9]);
  });
});

describe('catalog in Pub/Sub mode', () => {
  const organizer = { 'x-user-id': 'org-1', 'x-user-roles': 'business', 'x-business-id': 'biz-1' };

  it('publish waits for the drain, and survives it failing', async () => {
    for (const fail of [false, true]) {
      let drained = 0;
      const repo = new MemoryEventsRepo();
      const { app } = buildApp({
        repo, ping: async () => {},
        onPublished: async () => { drained++; if (fail) throw new Error('pubsub down'); },
      });
      const ev = (await app.inject({ method: 'POST', url: '/v1/events', headers: organizer, payload: eventInput({ slug: `drain-${fail}` }) })).json<{ id: string }>();
      const r = await app.inject({ method: 'POST', url: `/v1/events/${ev.id}/publish`, headers: organizer });
      expect(r.statusCode).toBe(200);
      expect(drained).toBe(1);
      await app.close();
    }
  });

  it('tick is for the scheduler only', async () => {
    const { app } = buildApp({ repo: new MemoryEventsRepo(), ping: async () => {}, tick: async () => ({ published: 2 }) });
    expect((await app.inject({ method: 'POST', url: '/internal/tick' })).statusCode).toBe(401);
    expect((await app.inject({ method: 'POST', url: '/internal/tick', headers: { 'x-user-id': 'user-1' } })).statusCode).toBe(401);
    const r = await app.inject({ method: 'POST', url: '/internal/tick', headers: { 'x-user-id': 'google:scheduler@p.iam.gserviceaccount.com' } });
    expect(r.statusCode).toBe(200);
    expect(r.json()).toEqual({ published: 2 });
    await app.close();
  });

  it('without a tick dependency the route does not exist', async () => {
    const { app } = buildApp({ repo: new MemoryEventsRepo(), ping: async () => {} });
    expect((await app.inject({ method: 'POST', url: '/internal/tick', headers: { 'x-user-id': 'google:x' } })).statusCode).toBe(404);
    await app.close();
  });

  it('config: each bus needs its own settings', () => {
    const base = { MONGO_URL: 'mongodb://m:27017' };
    expect(() => loadConfig({ ...base })).toThrow(/NATS_URL/);
    expect(() => loadConfig({ ...base, CATALOG_BUS: 'pubsub' })).toThrow(/PUBSUB_PROJECT/);
    expect(loadConfig({ ...base, CATALOG_BUS: 'pubsub', PUBSUB_PROJECT: 'p' }).CATALOG_BUS).toBe('pubsub');
    expect(loadConfig({ ...base, NATS_URL: 'nats://n:4222' }).CATALOG_BUS).toBe('nats');
  });
});
