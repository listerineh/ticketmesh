// Pub/Sub push delivery, used on GCP instead of the JetStream consumer
// (ADR 0009). Pub/Sub POSTs each message to /internal/pubsub/<subscription>;
// the sidecar's "google" rule admits only the push service account and sets
// X-User-Id. The same Processor runs, and the answer tells Pub/Sub what to do:
//   204 processed   503 transient (retry with backoff)   422 poison (retried,
//   then parked by the subscription's dead-letter policy).
import { ROOT_CONTEXT, SpanKind, propagation, trace } from '@opentelemetry/api';
import type { FastifyInstance } from 'fastify';
import type { Outcome, Result } from './consumer.js';

export interface Pushed {
  subject: string;
  data: string;
  attempt: number;
  messageId: string;
  attributes: Record<string, string>;
}

export class BadPushError extends Error {}

/** Reads {"message": {"data", "attributes", "messageId"}, "deliveryAttempt"}. */
export function parsePush(body: unknown): Pushed {
  const b = body as { message?: { data?: unknown; attributes?: unknown; messageId?: unknown }; deliveryAttempt?: unknown };
  const m = b?.message;
  if (!m || typeof m !== 'object') throw new BadPushError('no message');
  const attributes: Record<string, string> = {};
  if (m.attributes && typeof m.attributes === 'object') {
    for (const [k, v] of Object.entries(m.attributes as Record<string, unknown>)) attributes[k] = String(v);
  }
  const subject = attributes.subject;
  if (!subject) throw new BadPushError('no subject attribute');
  if (typeof m.data !== 'string' || !/^[A-Za-z0-9+/]*={0,2}$/.test(m.data)) throw new BadPushError('data is not base64');
  const attempt = typeof b.deliveryAttempt === 'number' && b.deliveryAttempt > 0 ? b.deliveryAttempt : 1;
  return { subject, data: Buffer.from(m.data, 'base64').toString('utf8'), attempt, messageId: String(m.messageId ?? ''), attributes };
}

export const STATUS: Record<Outcome, number> = { ack: 204, retry: 503, poison: 422 };

const tracer = trace.getTracer('notifier-pubsub');

export function registerPush(app: FastifyInstance, process: (subject: string, body: string) => Promise<Result>): void {
  // A push envelope carries a whole base64 event: above the 1 KiB the buyer routes allow.
  app.post<{ Params: { subscription: string } }>('/internal/pubsub/:subscription', { bodyLimit: 64 * 1024 }, async (req, reply) => {
    const caller = req.headers['x-user-id'];
    if (typeof caller !== 'string' || !caller.startsWith('google:')) {
      return reply.status(401).send({ error: { code: 'unauthorized', message: 'push only', request_id: req.id } });
    }
    let pushed: Pushed;
    try {
      pushed = parsePush(req.body);
    } catch (err) {
      req.log.error({ err: String(err), subscription: req.params.subscription }, 'bad push');
      return reply.status(422).send();
    }
    const parent = propagation.extract(ROOT_CONTEXT, pushed.attributes);
    return tracer.startActiveSpan(
      `${pushed.subject} process`,
      {
        kind: SpanKind.CONSUMER,
        attributes: { 'messaging.system': 'gcp_pubsub', 'messaging.destination.name': pushed.subject, 'messaging.gcp_pubsub.delivery_attempt': pushed.attempt },
      },
      parent,
      async (span) => {
        try {
          const res = await process(pushed.subject, pushed.data);
          span.setAttributes({ 'ticketmesh.outcome': res.outcome, 'ticketmesh.duplicate': res.duplicate });
          const fields = { subscription: req.params.subscription, message_id: res.messageId, attempt: pushed.attempt };
          if (res.outcome === 'ack') req.log.info(fields, res.duplicate ? 'duplicate delivery ignored' : 'notification recorded');
          else req.log.warn({ ...fields, err: String(res.err) }, res.outcome === 'retry' ? 'transient failure, Pub/Sub will retry' : 'poison, the dead-letter policy will park it');
          return reply.status(STATUS[res.outcome]).send();
        } finally {
          span.end();
        }
      },
    );
  });
}
