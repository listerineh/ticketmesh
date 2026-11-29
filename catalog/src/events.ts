import { randomUUID } from 'node:crypto';
import type { CatalogEvent } from './domain.js';

// Shape of contracts/events/catalog.event.published.v1.schema.json. The
// contract test validates buildPublishedEnvelope's output against that file.

export const EVENT_PUBLISHED_SUBJECT = 'catalog.event.published';
export const EVENT_PUBLISHED_TYPE = 'ticketmesh.catalog.event.published.v1';

export interface EventPublishedEnvelope {
  specversion: '1.0';
  id: string;
  type: typeof EVENT_PUBLISHED_TYPE;
  source: '/catalog';
  time: string;
  subject: string;
  datacontenttype: 'application/json';
  data: {
    eventId: string;
    slug: string;
    startsAt: string;
    currency: string;
    capacity: number;
    seatMap: { sections: Array<{ id: string; priceCents: number; rows: Array<{ label: string; seats: number }> }> };
  };
}

/**
 * Builds the integration event for a published catalog event. Only what
 * consumers need crosses the boundary: no names, venue or createdBy.
 */
export function buildPublishedEnvelope(ev: CatalogEvent, now: Date, id: string = randomUUID()): EventPublishedEnvelope {
  return {
    specversion: '1.0',
    id,
    type: EVENT_PUBLISHED_TYPE,
    source: '/catalog',
    time: now.toISOString(),
    subject: ev.id,
    datacontenttype: 'application/json',
    data: {
      eventId: ev.id,
      slug: ev.slug,
      startsAt: ev.startsAt,
      currency: ev.currency,
      capacity: ev.capacity,
      seatMap: {
        sections: ev.seatMap.sections.map((s) => ({
          id: s.id,
          priceCents: s.priceCents,
          rows: s.rows.map((r) => ({ label: r.label, seats: r.seats })),
        })),
      },
    },
  };
}
