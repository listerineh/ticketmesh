import { z } from 'zod';

// The seat map stores layout only. Per-seat state (available/held/sold)
// belongs to the inventory service, so an event document stays a few KiB.
const Row = z.object({
  label: z.string().trim().min(1).max(8),
  seats: z.number().int().min(1).max(200),
});

const Section = z.object({
  id: z.string().regex(/^[a-z0-9-]{1,32}$/, 'lowercase letters, digits and dashes'),
  name: z.string().trim().min(1).max(80),
  priceCents: z.number().int().min(0).max(10_000_000),
  rows: z.array(Row).min(1).max(100),
});

export const EventCreate = z
  .object({
    slug: z.string().regex(/^[a-z0-9]+(?:-[a-z0-9]+)*$/, 'kebab-case').max(80),
    name: z.string().trim().min(1).max(200),
    venue: z.object({
      name: z.string().trim().min(1).max(200),
      city: z.string().trim().min(1).max(100),
    }),
    startsAt: z.iso.datetime({ offset: true }),
    currency: z.string().regex(/^[A-Z]{3}$/, 'ISO 4217 code'),
    seatMap: z.object({ sections: z.array(Section).min(1).max(50) }),
  })
  .strict()
  .superRefine((ev, ctx) => {
    const ids = new Set<string>();
    ev.seatMap.sections.forEach((s, i) => {
      if (ids.has(s.id)) {
        ctx.addIssue({ code: 'custom', path: ['seatMap', 'sections', i, 'id'], message: 'duplicate section id' });
      }
      ids.add(s.id);
      const labels = new Set<string>();
      s.rows.forEach((r, j) => {
        if (labels.has(r.label)) {
          ctx.addIssue({ code: 'custom', path: ['seatMap', 'sections', i, 'rows', j, 'label'], message: 'duplicate row label' });
        }
        labels.add(r.label);
      });
    });
  });

export type EventCreate = z.infer<typeof EventCreate>;

export const EventStatus = z.enum(['draft', 'published', 'cancelled']);
export type EventStatus = z.infer<typeof EventStatus>;

export interface CatalogEvent extends EventCreate {
  id: string;
  status: EventStatus;
  capacity: number;
  /** Organizer who created the event: X-User-Id set by the auth sidecar. */
  createdBy: string;
  createdAt: string;
  updatedAt: string;
}

export function capacityOf(seatMap: EventCreate['seatMap']): number {
  return seatMap.sections.reduce((sum, s) => sum + s.rows.reduce((n, r) => n + r.seats, 0), 0);
}

export const ListQuery = z
  .object({
    status: EventStatus.optional(),
    limit: z.coerce.number().int().min(1).max(100).default(20),
    cursor: z.string().max(200).optional(),
  })
  .strict();
export type ListQuery = z.infer<typeof ListQuery>;

export class ConflictError extends Error {}
export class NotFoundError extends Error {}
export class ForbiddenError extends Error {}
export class InvalidCursorError extends Error {}
