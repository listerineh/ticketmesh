import { setTimeout as sleep } from 'node:timers/promises';
import { jetstream, jetstreamManager } from '@nats-io/jetstream';
import { connect, type NatsConnection, type Subscription } from '@nats-io/transport-node';
import { MongoClient } from 'mongodb';
import { buildApp, loggerSerializers } from './app.js';
import { loadConfig } from './config.js';
import { LIVE_PREFIX, type LivePublisher, Processor, Runner } from './consumer.js';
import { EventHub, forwardAvailability } from './event-hub.js';
import { AVAILABILITY_SUBJECT, type Notification } from './events.js';
import { Hub } from './hub.js';
import { registerPush } from './pubsub.js';
import { MongoNotificationStore } from './store.js';
import { shutdownTelemetry } from './telemetry.js';

const cfg = loadConfig(process.env);
const pubsub = cfg.NOTIFIER_BUS === 'pubsub';

const mongo = new MongoClient(cfg.MONGO_URL, { retryWrites: false, serverSelectionTimeoutMS: 5_000, appName: 'notifier' });
await mongo.connect();
const store = new MongoNotificationStore(mongo.db(cfg.MONGO_DB));
await store.ensureIndexes();

const hub = new Hub(cfg.NOTIFIER_MAX_SOCKETS_PER_BUYER);
// Events' public channels (C3): inventory's changes arrive on core NATS
// locally (every replica gets each one) and by Pub/Sub push on GCP (one
// instance, see below).
const events = new EventHub({ perIp: cfg.NOTIFIER_EVENT_SOCKETS_PER_IP, perInstance: cfg.NOTIFIER_EVENT_SOCKETS_MAX });
// NATS locally: a durable JetStream consumer, and live fan-out to every
// replica on core NATS. On GCP (Pub/Sub push, Cloud Run): no connection at
// all, and the notifier runs as ONE instance, so the live push goes straight
// to this process's hub (ADR 0009).
const nc: NatsConnection | undefined = pubsub ? undefined : await connect({ servers: cfg.NATS_URL!, name: 'notifier', maxReconnectAttempts: -1 });

const { app, startDraining } = buildApp({
  store,
  hub,
  events,
  ticketTtlMs: cfg.NOTIFIER_TICKET_TTL_MS,
  ping: async () => {
    await store.ping();
    await nc?.flush();
  },
  logger: { level: cfg.LOG_LEVEL, base: { service: 'notifier' }, serializers: loggerSerializers },
});

let live: Subscription | undefined;
let availability: Subscription | undefined;
let runner: Runner | undefined;
if (nc) {
  live = nc.subscribe(`${LIVE_PREFIX}*`, {
    callback: (err, msg) => {
      if (err) return app.log.warn({ err: String(err) }, 'live subscription error');
      try {
        hub.push(msg.json<Notification>());
      } catch (e) {
        app.log.warn({ err: String(e) }, 'bad live message');
      }
    },
  });
  availability = nc.subscribe(AVAILABILITY_SUBJECT, {
    callback: (err, msg) => {
      if (err) return app.log.warn({ err: String(err) }, 'availability subscription error');
      const res = forwardAvailability(events, msg.string());
      if (res.outcome !== 'ack') app.log.warn({ err: String(res.err) }, 'bad availability change');
    },
  });
  runner = new Runner(await jetstreamManager(nc), jetstream(nc), new Processor(store, nc), app.log);
  runner.start();
} else {
  const inProcess: LivePublisher = { publish: (_subject, data) => void hub.push(JSON.parse(data) as Notification) };
  const processor = new Processor(store, inProcess);
  registerPush(app, async (subject, body) =>
    subject === AVAILABILITY_SUBJECT ? forwardAvailability(events, body) : processor.process(subject, body),
  );
}

await app.listen({ host: cfg.NOTIFIER_HOST, port: cfg.NOTIFIER_PORT });
app.log.info({ bus: cfg.NOTIFIER_BUS }, 'started');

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
  events.closeAll();
  await app.close();
  await runner?.stop();
  live?.unsubscribe();
  availability?.unsubscribe();
  await nc?.drain();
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
