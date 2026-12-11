import { setTimeout as sleep } from 'node:timers/promises';
import { MongoClient } from 'mongodb';
import { buildApp } from './app.js';
import { loadConfig } from './config.js';
import { NatsPublisher } from './nats.js';
import { PubSubPublisher, drain } from './pubsub.js';
import { MongoOutboxStore, Relay } from './outbox.js';
import { MongoEventsRepo } from './repo.js';
import { MongoVenuesRepo } from './venues.js';
import { shutdownTelemetry } from './telemetry.js';

const cfg = loadConfig(process.env);

const mongo = new MongoClient(cfg.MONGO_URL, { retryWrites: false, serverSelectionTimeoutMS: 5_000, appName: 'catalog' });
await mongo.connect();
const db = mongo.db(cfg.MONGO_DB);
const repo = new MongoEventsRepo(db, mongo);
await repo.ensureIndexes();
// Events saved before C12 get their city key; after the first start this updates nothing.
await repo.backfillCityKeys();
const venues = new MongoVenuesRepo(db);
await venues.ensureIndexes();
const outbox = new MongoOutboxStore(db);
await outbox.ensureIndexes();

// NATS locally; on Cloud Run (scale to zero) Pub/Sub, with no relay loop:
// the outbox is drained after each publish and by the scheduler's tick.
const pubsub = cfg.CATALOG_BUS === 'pubsub';
const nats = pubsub ? undefined : await NatsPublisher.connect(cfg.NATS_URL!);
const publisher = nats ?? new PubSubPublisher(cfg.PUBSUB_PROJECT!, { emulatorHost: cfg.PUBSUB_EMULATOR_HOST });

const { app, startDraining } = buildApp({
  repo,
  venues,
  // Ready only when both the database and the broker answer.
  ping: async () => {
    await repo.ping();
    await nats?.ping();
  },
  logger: { level: cfg.LOG_LEVEL, base: { service: 'catalog' } },
  onPublished: () => (pubsub ? drain(() => relay.runOnce()) : relay.notify()),
  ...(pubsub ? { tick: async () => ({ published: await drain(() => relay.runOnce()) }) } : {}),
});

const relay = new Relay({ store: outbox, publisher, logger: app.log });
if (!pubsub) relay.start();

await app.listen({ host: cfg.CATALOG_HOST, port: cfg.CATALOG_PORT });

let stopping = false;
async function shutdown(signal: string): Promise<void> {
  if (stopping) return;
  stopping = true;
  app.log.info({ signal }, 'draining');
  startDraining();
  await sleep(cfg.CATALOG_DRAIN_DELAY_MS);
  const force = setTimeout(() => {
    app.log.error('shutdown timed out');
    process.exit(1);
  }, cfg.CATALOG_SHUTDOWN_TIMEOUT_MS);
  force.unref();
  await app.close(); // stops accepting, waits for in-flight requests
  // The relay goes after the HTTP server: a publish that just committed still
  // gets its outbox row sent before we disconnect. Rows left over are sent by
  // any replica after the lease expires.
  await relay.stop();
  await nats?.close();
  await mongo.close();
  app.log.info('stopped');
  await shutdownTelemetry(); // last, so the shutdown logs and spans are flushed
}

for (const sig of ['SIGTERM', 'SIGINT'] as const) {
  process.once(sig, () => {
    shutdown(sig).then(
      () => process.exit(0),
      (err: unknown) => {
        app.log.error({ err }, 'shutdown failed');
        process.exit(1);
      },
    );
  });
}
