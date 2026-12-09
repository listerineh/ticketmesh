import { z } from 'zod';

const Env = z.object({
  // Loopback by default: only its sidecar reaches it.
  NOTIFIER_HOST: z.string().default('127.0.0.1'),
  NOTIFIER_PORT: z.coerce.number().int().min(1).max(65535).default(3001),
  // retryWrites=false keeps us within Firestore's MongoDB compatibility (ADR 0001).
  MONGO_URL: z.url({ protocol: /^mongodb(\+srv)?$/ }),
  MONGO_DB: z.string().min(1).default('notifier'),
  // The message bus: NATS JetStream locally, Pub/Sub push on GCP (ADR 0009).
  NOTIFIER_BUS: z.enum(['nats', 'pubsub']).default('nats'),
  NATS_URL: z.url({ protocol: /^nats$/ }).optional(),
  // A WebSocket ticket is single-use and short-lived: it only bridges an
  // authenticated POST to the browser's upgrade request.
  NOTIFIER_TICKET_TTL_MS: z.coerce.number().int().min(1_000).max(300_000).default(30_000),
  NOTIFIER_MAX_SOCKETS_PER_BUYER: z.coerce.number().int().min(1).max(100).default(5),
  // An event's public channel (C3): sockets per client address and event, and
  // in all on this instance.
  NOTIFIER_EVENT_SOCKETS_PER_IP: z.coerce.number().int().min(1).max(10_000).default(4),
  NOTIFIER_EVENT_SOCKETS_MAX: z.coerce.number().int().min(1).max(1_000_000).default(10_000),
  NOTIFIER_SHUTDOWN_TIMEOUT_MS: z.coerce.number().int().min(0).default(15_000),
  NOTIFIER_DRAIN_DELAY_MS: z.coerce.number().int().min(0).default(0),
  LOG_LEVEL: z.enum(['fatal', 'error', 'warn', 'info', 'debug', 'trace']).default('info'),
}).superRefine((c, ctx) => {
  if (c.NOTIFIER_BUS === 'nats' && !c.NATS_URL) ctx.addIssue({ code: 'custom', path: ['NATS_URL'], message: 'required when NOTIFIER_BUS=nats' });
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
