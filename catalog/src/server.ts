import { setTimeout as sleep } from 'node:timers/promises';
import { MongoClient } from 'mongodb';
import { buildApp } from './app.js';
import { loadConfig } from './config.js';
import { MongoEventsRepo } from './repo.js';
import { shutdownTelemetry } from './telemetry.js';

const cfg = loadConfig(process.env);

const mongo = new MongoClient(cfg.MONGO_URL, { retryWrites: false, serverSelectionTimeoutMS: 5_000, appName: 'catalog' });
await mongo.connect();
const db = mongo.db(cfg.MONGO_DB);
const repo = new MongoEventsRepo(db);
await repo.ensureIndexes();

const { app, startDraining } = buildApp({
  repo,
  ping: () => repo.ping(),
  logger: { level: cfg.LOG_LEVEL, base: { service: 'catalog' } },
});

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
