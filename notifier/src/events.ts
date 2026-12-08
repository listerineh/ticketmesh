// What the notifier reads: orders.order.{paid,cancelled,expired,refunded} v1
// (contracts/events/). Tolerant reader: unknown fields are ignored, so
// producers may add optional fields; what we read is validated strictly.
import { z } from 'zod';

export const OUTCOME_SUBJECTS = [
  'orders.order.paid',
  'orders.order.cancelled',
  'orders.order.expired',
  'orders.order.refunded',
] as const;

export type OutcomeKind = 'paid' | 'cancelled' | 'expired' | 'refunded';

const Data = z.object({
  orderId: z.uuid(),
  buyerId: z.string().min(1).max(128),
  eventId: z.uuid(),
  // Empty for an order of places only (phase 12): its zones are not read here.
  seatIds: z.array(z.string().regex(/^[A-Za-z0-9-]{1,64}$/)).max(10),
  totalCents: z.number().int().min(0),
  currency: z.string().regex(/^[A-Z]{3}$/),
  paymentId: z.uuid().optional(),
  reason: z.enum(['declined', 'invalid_token']).optional(),
});

const Envelope = z.object({
  specversion: z.literal('1.0'),
  id: z.uuid(),
  type: z.enum(OUTCOME_SUBJECTS.map((s) => `ticketmesh.${s}.v1`) as [string, ...string[]]),
  time: z.iso.datetime({ offset: true }),
  data: Data,
});

/** What a buyer sees: in the history and pushed over the WebSocket. */
export interface Notification {
  /** The CloudEvents id: one notification per event, whatever the redeliveries. */
  id: string;
  buyerId: string;
  orderId: string;
  kind: OutcomeKind;
  /** When the order reached this state (the event time). */
  at: string;
  eventId: string;
  seatIds: string[];
  totalCents: number;
  currency: string;
  paymentId?: string;
  reason?: 'declined' | 'invalid_token';
}

export class PoisonMessageError extends Error {}

/** Parses an order outcome; throws PoisonMessageError if it never can be. */
export function parseOutcome(subject: string, body: string): Notification {
  if (!(OUTCOME_SUBJECTS as readonly string[]).includes(subject)) {
    throw new PoisonMessageError(`unexpected subject ${subject}`);
  }
  let raw: unknown;
  try {
    raw = JSON.parse(body);
  } catch {
    throw new PoisonMessageError('body is not JSON');
  }
  const parsed = Envelope.safeParse(raw);
  if (!parsed.success) {
    throw new PoisonMessageError(parsed.error.issues.map((i) => `${i.path.join('.')}: ${i.message}`).join('; '));
  }
  const ev = parsed.data;
  if (ev.type !== `ticketmesh.${subject}.v1`) throw new PoisonMessageError(`type ${ev.type} on subject ${subject}`);
  const d = ev.data;
  const kind = subject.slice('orders.order.'.length) as OutcomeKind;
  return {
    id: ev.id,
    buyerId: d.buyerId,
    orderId: d.orderId,
    kind,
    at: ev.time,
    eventId: d.eventId,
    seatIds: d.seatIds,
    totalCents: d.totalCents,
    currency: d.currency,
    ...(d.paymentId ? { paymentId: d.paymentId } : {}),
    ...(d.reason ? { reason: d.reason } : {}),
  };
}
