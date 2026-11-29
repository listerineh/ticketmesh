import { z } from 'zod';

const Env = z.object({
  CATALOG_HOST: z.string().default('0.0.0.0'),
  CATALOG_PORT: z.coerce.number().int().min(1).max(65535).default(3000),
  // retryWrites=false keeps us within Firestore's MongoDB compatibility (ADR 0001).
  MONGO_URL: z.url({ protocol: /^mongodb(\+srv)?$/ }),
  MONGO_DB: z.string().min(1).default('catalog'),
  // The message bus: NATS JetStream locally, Pub/Sub on GCP (ADR 0009).
  CATALOG_BUS: z.enum(['nats', 'pubsub']).default('nats'),
  NATS_URL: z.url({ protocol: /^nats$/ }).optional(),
  PUBSUB_PROJECT: z.string().min(1).optional(),
  // host:port of the Pub/Sub emulator; unset on GCP.
  PUBSUB_EMULATOR_HOST: z.string().min(1).optional(),
  CATALOG_SHUTDOWN_TIMEOUT_MS: z.coerce.number().int().min(0).default(15_000),
  CATALOG_DRAIN_DELAY_MS: z.coerce.number().int().min(0).default(0),
  LOG_LEVEL: z.enum(['fatal', 'error', 'warn', 'info', 'debug', 'trace']).default('info'),
}).superRefine((c, ctx) => {
  if (c.CATALOG_BUS === 'nats' && !c.NATS_URL) ctx.addIssue({ code: 'custom', path: ['NATS_URL'], message: 'required when CATALOG_BUS=nats' });
  if (c.CATALOG_BUS === 'pubsub' && !c.PUBSUB_PROJECT) ctx.addIssue({ code: 'custom', path: ['PUBSUB_PROJECT'], message: 'required when CATALOG_BUS=pubsub' });
});

export type Config = z.infer<typeof Env>;

/** Parses the environment, failing at startup with every problem listed. */
export function loadConfig(env: NodeJS.ProcessEnv): Config {
  const parsed = Env.safeParse(env);
  if (!parsed.success) {
    const problems = parsed.error.issues.map((i) => `${i.path.join('.')}: ${i.message}`).join('; ');
    throw new Error(`invalid configuration: ${problems}`);
  }
  return parsed.data;
}
