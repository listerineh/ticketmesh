import { z } from 'zod';

const Env = z.object({
  CATALOG_HOST: z.string().default('0.0.0.0'),
  CATALOG_PORT: z.coerce.number().int().min(1).max(65535).default(3000),
  // retryWrites=false keeps us within Firestore's MongoDB compatibility (ADR 0001).
  MONGO_URL: z.url({ protocol: /^mongodb(\+srv)?$/ }),
  MONGO_DB: z.string().min(1).default('catalog'),
  NATS_URL: z.url({ protocol: /^nats$/ }),
  CATALOG_SHUTDOWN_TIMEOUT_MS: z.coerce.number().int().min(0).default(15_000),
  CATALOG_DRAIN_DELAY_MS: z.coerce.number().int().min(0).default(0),
  LOG_LEVEL: z.enum(['fatal', 'error', 'warn', 'info', 'debug', 'trace']).default('info'),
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
