import { setTimeout as sleep } from 'node:timers/promises';
import { jetstream, jetstreamManager } from '@nats-io/jetstream';
import { connect } from '@nats-io/transport-node';
import { MongoClient } from 'mongodb';
import { buildApp, loggerSerializers } from './app.js';
import { loadConfig } from './config.js';
import { LIVE_PREFIX, Processor, Runner } from './consumer.js';
import type { Notification } from './events.js';
import { Hub } from './hub.js';
import { MongoNotificationStore } from './store.js';
import { shutdownTelemetry } from './telemetry.js';

const cfg = loadConfig(process.env);

const mongo = new MongoClient(cfg.MONGO_URL, { retryWrites: false, serverSelectionTimeoutMS: 5_000, appName: 'notifier' });
await mongo.connect();
const store = new MongoNotificationStore(mongo.db(cfg.MONGO_DB));
await store.ensureIndexes();

const nc = await connect({ servers: cfg.NATS_URL, name: 'notifier', maxReconnectAttempts: -1 });
const hub = new Hub(cfg.NOTIFIER_MAX_SOCKETS_PER_BUYER);

const { app, startDraining } = buildApp({
  store,
  hub,
  ticketTtlMs: cfg.NOTIFIER_TICKET_TTL_MS,
  ping: async () => {
    await store.ping();
    await nc.flush();
  },
  logger: { level: cfg.LOG_LEVEL, base: { service: 'notifier' }, serializers: loggerSerializers },
});

// Live fan-out: every instance hears every notification and pushes it to the
// sockets it holds. Core NATS, not JetStream: nothing to replay, the history
// endpoint covers a buyer who was offline.
const live = nc.subscribe(`${LIVE_PREFIX}*`, {
  callback: (err, msg) => {
    if (err) return app.log.warn({ err: String(err) }, 'live subscription error');
    try {
      hub.push(msg.json<Notification>());
    } catch (e) {
      app.log.warn({ err: String(e) }, 'bad live message');
    }
  },
});

const runner = new Runner(await jetstreamManager(nc), jetstream(nc), new Processor(store, nc), app.log);
runner.start();

await app.listen({ host: cfg.NOTIFIER_HOST, port: cfg.NOTIFIER_PORT });

let stopping = false;
async function shutdown(signal: string): Promise<void> {
  if (stopping) return;
  stopping = true;
  app.log.info({ signal }, 'draining');
  startDraining();
  await sleep(cfg.NOTIFIER_DRAIN_DELAY_MS);
  const force = setTimeout(() => {
    app.log.error('shutdown timed out');
    process.exit(1);
  }, cfg.NOTIFIER_SHUTDOWN_TIMEOUT_MS);
  force.unref();
  // WebSockets would keep app.close() waiting forever: tell clients to go
  // elsewhere (1001), then stop accepting and finish in-flight requests.
  hub.closeAll();
  await app.close();
  await runner.stop();
  live.unsubscribe();
  await nc.drain();
  await mongo.close();
  app.log.info('stopped');
  await shutdownTelemetry();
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
