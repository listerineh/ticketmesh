import { randomUUID } from 'node:crypto';
import { type CatalogEvent, type Limits, SeatMap, isV2 } from './domain.js';

// Shapes of contracts/events/catalog.event.published.v{1,2}.schema.json. The
// contract tests validate buildPublishedEnvelope's output against those files.
// An event with layout v1 (sections) is published as v1, so consumers that
// only know v1 keep working; an event with blocks is published as v2.

export const EVENT_PUBLISHED_SUBJECT = 'catalog.event.published';
export const EVENT_PUBLISHED_TYPE = 'ticketmesh.catalog.event.published.v1';
export const EVENT_PUBLISHED_V2_TYPE = 'ticketmesh.catalog.event.published.v2';

interface Envelope<T extends string, D> {
  specversion: '1.0';
  id: string;
  type: T;
  source: '/catalog';
  time: string;
  subject: string;
  datacontenttype: 'application/json';
  data: D;
}

interface CommonData {
  eventId: string;
  businessId?: string;
  slug: string;
  startsAt: string;
  currency: string;
  capacity: number;
}

type V1Row = { label: string; seats: number };
type V2Row = V1Row & { gaps?: number[]; removed?: number[] };
type V2Block =
  | { kind: 'seated'; id: string; priceCents: number; rows: V2Row[] }
  | { kind: 'standing'; id: string; priceCents: number; capacity: number };

export type EventPublishedV1 = Envelope<
  typeof EVENT_PUBLISHED_TYPE,
  CommonData & { seatMap: { sections: Array<{ id: string; priceCents: number; rows: V1Row[] }> } }
>;
export type EventPublishedV2 = Envelope<
  typeof EVENT_PUBLISHED_V2_TYPE,
  CommonData & { seatMap: { blocks: V2Block[] }; limits?: Limits }
>;
export type EventPublishedEnvelope = EventPublishedV1 | EventPublishedV2;

/**
 * Builds the integration event for a published catalog event. Only what
 * consumers need crosses the boundary: no names, venue or createdBy. The
 * owning business goes along when there is one (promotions checks codes
 * against it, ADR 0013); an event from before businesses has none.
 */
export function buildPublishedEnvelope(
  ev: CatalogEvent,
  now: Date,
  businessId?: string,
  id: string = randomUUID(),
): EventPublishedEnvelope {
  // Only a complete event is published (`missingParts`), so its layout is the priced one.
  const seatMap = SeatMap.parse(ev.seatMap);
  const head = {
    specversion: '1.0' as const,
    id,
    source: '/catalog' as const,
    time: now.toISOString(),
    subject: ev.id,
    datacontenttype: 'application/json' as const,
  };
  const common: CommonData = {
    eventId: ev.id,
    ...(businessId ? { businessId } : {}),
    slug: ev.slug,
    startsAt: ev.startsAt,
    currency: ev.currency,
    capacity: ev.capacity,
  };
  if (!isV2(seatMap)) {
    return {
      ...head,
      type: EVENT_PUBLISHED_TYPE,
      data: {
        ...common,
        seatMap: {
          sections: seatMap.sections.map((s) => ({
            id: s.id,
            priceCents: s.priceCents,
            rows: s.rows.map((r) => ({ label: r.label, seats: r.seats })),
          })),
        },
      },
    };
  }
  const blocks: V2Block[] = seatMap.blocks.map((b) =>
    b.kind === 'standing'
      ? { kind: 'standing', id: b.id, priceCents: b.priceCents, capacity: b.capacity }
      : {
          kind: 'seated',
          id: b.id,
          priceCents: b.priceCents,
          rows: b.rows.map((r) => ({
            label: r.label,
            seats: r.seats,
            ...(r.gaps?.length ? { gaps: r.gaps } : {}),
            ...(r.removed?.length ? { removed: r.removed } : {}),
          })),
        },
  );
  return {
    ...head,
    type: EVENT_PUBLISHED_V2_TYPE,
    data: { ...common, seatMap: { blocks }, ...(ev.limits ? { limits: ev.limits } : {}) },
  };
}

export const EVENT_UNPUBLISHED_SUBJECT = 'catalog.event.unpublished';
export const EVENT_UNPUBLISHED_TYPE = 'ticketmesh.catalog.event.unpublished.v1';

/** contracts/events/catalog.event.unpublished.v1.schema.json: an admin took the event off sale (C22). */
export type EventUnpublishedEnvelope = Envelope<
  typeof EVENT_UNPUBLISHED_TYPE,
  { eventId: string; businessId: string; version: number }
>;

export const EVENT_CANCELLED_SUBJECT = 'catalog.event.cancelled';
export const EVENT_CANCELLED_TYPE = 'ticketmesh.catalog.event.cancelled.v1';

/** contracts/events/catalog.event.cancelled.v1.schema.json: an admin cancelled the event for good (C23). */
export type EventCancelledEnvelope = Envelope<
  typeof EVENT_CANCELLED_TYPE,
  { eventId: string; businessId: string; version: number; reason: string }
>;

export function buildCancelledEnvelope(
  ev: Pick<CatalogEvent, 'id' | 'version'>,
  businessId: string,
  reason: string,
  now: Date,
  id: string = randomUUID(),
): EventCancelledEnvelope {
  return {
    specversion: '1.0',
    id,
    type: EVENT_CANCELLED_TYPE,
    source: '/catalog',
    time: now.toISOString(),
    subject: ev.id,
    datacontenttype: 'application/json',
    data: { eventId: ev.id, businessId, version: ev.version, reason },
  };
}

export function buildUnpublishedEnvelope(
  ev: Pick<CatalogEvent, 'id' | 'version'>,
  businessId: string,
  now: Date,
  id: string = randomUUID(),
): EventUnpublishedEnvelope {
  return {
    specversion: '1.0',
    id,
    type: EVENT_UNPUBLISHED_TYPE,
    source: '/catalog',
    time: now.toISOString(),
    subject: ev.id,
    datacontenttype: 'application/json',
    data: { eventId: ev.id, businessId, version: ev.version },
  };
}
