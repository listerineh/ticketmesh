// Google Cloud Pub/Sub transport, used on GCP instead of NATS (ADR 0009).
//
// Locally the catalog publishes to NATS JetStream (nats.ts). On Cloud Run,
// which scales to zero, nothing runs in the background, so the outbox is
// drained right after the publish request commits, and Cloud Scheduler calls
// POST /internal/tick to retry whatever that left behind. Publishing goes
// over Pub/Sub's REST API (one topic per stream: the subject's first token;
// the subject travels as an attribute), with a token from the metadata
// server, or to the emulator without one.
import type { FastifyInstance } from 'fastify';
import type { OutboxMessage, Publisher } from './outbox.js';

export const METADATA_TOKEN_URL = 'http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token';
export const PUBSUB_API = 'https://pubsub.googleapis.com';

type Fetch = typeof fetch;

/** The service account's access token, cached until shortly before expiry. */
export class MetadataToken {
  private token = '';
  private expiresAt = 0;

  constructor(
    private readonly fetchFn: Fetch = fetch,
    private readonly now: () => number = Date.now,
  ) {}

  async get(): Promise<string> {
    if (this.token && this.now() < this.expiresAt - 60_000) return this.token;
    const res = await this.fetchFn(METADATA_TOKEN_URL, { headers: { 'Metadata-Flavor': 'Google' } });
    if (!res.ok) throw new Error(`metadata token: ${res.status}`);
    const body = (await res.json()) as { access_token: string; expires_in: number };
    this.token = body.access_token;
    this.expiresAt = this.now() + body.expires_in * 1000;
    return this.token;
  }
}

export class PubSubPublisher implements Publisher {
  private readonly base: string;
  private readonly token: (() => Promise<string>) | undefined;

  constructor(
    private readonly project: string,
    opts: { emulatorHost?: string | undefined; fetchFn?: Fetch; token?: () => Promise<string> } = {},
  ) {
    this.fetchFn = opts.fetchFn ?? fetch;
    this.base = opts.emulatorHost ? `http://${opts.emulatorHost}` : PUBSUB_API;
    const meta = new MetadataToken(this.fetchFn);
    this.token = opts.emulatorHost ? undefined : (opts.token ?? (() => meta.get()));
  }

  private readonly fetchFn: Fetch;

  async publish(msg: OutboxMessage): Promise<{ duplicate: boolean }> {
    const topic = msg.subject.split('.')[0];
    const attributes: Record<string, string> = { subject: msg.subject, outbox_id: msg.id };
    if (msg.traceparent) attributes.traceparent = msg.traceparent;
    const headers: Record<string, string> = { 'Content-Type': 'application/json' };
    if (this.token) headers.Authorization = `Bearer ${await this.token()}`;
    const res = await this.fetchFn(`${this.base}/v1/projects/${this.project}/topics/${topic}:publish`, {
      method: 'POST',
      headers,
      body: JSON.stringify({ messages: [{ data: Buffer.from(JSON.stringify(msg.payload)).toString('base64'), attributes }] }),
      signal: AbortSignal.timeout(10_000),
    });
    if (!res.ok) throw new Error(`pubsub publish ${msg.subject}: ${res.status}`);
    // Pub/Sub has no publisher-side dedup: consumers rely on their inbox.
    return { duplicate: false };
  }
}

/** Publishes pending outbox rows now (no relay loop on Cloud Run). */
export async function drain(runOnce: () => Promise<number>, maxPasses = 20): Promise<number> {
  let total = 0;
  for (let i = 0; i < maxPasses; i++) {
    const n = await runOnce();
    total += n;
    if (n === 0) break;
  }
  return total;
}

/** POST /internal/tick, for Cloud Scheduler. The sidecar's "google" rule
 * admits only the scheduler's service account and sets X-User-Id. */
export function registerTick(app: FastifyInstance, tick: () => Promise<Record<string, number>>): void {
  app.post('/internal/tick', async (req, reply) => {
    const caller = req.headers['x-user-id'];
    if (typeof caller !== 'string' || !caller.startsWith('google:')) {
      return reply.status(401).send({ error: { code: 'unauthorized', message: 'scheduler only', request_id: req.id } });
    }
    const done = await tick();
    req.log.info(done, 'tick');
    return done;
  });
}
