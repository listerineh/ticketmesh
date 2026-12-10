import { z } from 'zod';

// The seat map stores layout only. Per-seat state (available/held/sold)
// belongs to the inventory service, so an event document stays a few KiB.
const Row = z.object({
  label: z.string().trim().min(1).max(8),
  seats: z.number().int().min(1).max(200),
});

export const blockId = z.string().regex(/^[a-z0-9-]{1,32}$/, 'lowercase letters, digits and dashes');
const price = z.number().int().min(0).max(10_000_000);

// Layout v1: sections of rows x seats (the events seeded and published so far).
const Section = z.object({
  id: blockId,
  name: z.string().trim().min(1).max(80),
  priceCents: price,
  rows: z.array(Row).min(1).max(100),
});
const SeatMapV1 = z.object({ sections: z.array(Section).min(1).max(50) }).strict();

// Layout v2 (phase 12): blocks, seated or standing, mixed in one venue.
// Seat numbers never change: a removed seat is skipped, an aisle is a gap
// after a seat, so inventory's seat ids (block-row-number) stay stable.
export const SeatedRow = Row.extend({
  gaps: z.array(z.number().int().min(1)).max(50).optional(),
  removed: z.array(z.number().int().min(1)).max(200).optional(),
}).strict();
const SeatedBlock = z.object({
  kind: z.literal('seated'),
  id: blockId,
  name: z.string().trim().min(1).max(80),
  priceCents: price,
  rows: z.array(SeatedRow).min(1).max(100),
}).strict();
const StandingBlock = z.object({
  kind: z.literal('standing'),
  id: blockId,
  name: z.string().trim().min(1).max(80),
  priceCents: price,
  capacity: z.number().int().min(1).max(100_000),
}).strict();
const Block = z.discriminatedUnion('kind', [SeatedBlock, StandingBlock]);
const SeatMapV2 = z.object({ blocks: z.array(Block).min(1).max(50) }).strict();

export const SeatMap = z.union([SeatMapV1, SeatMapV2]);
export type SeatMap = z.infer<typeof SeatMap>;
export type SeatMapBlock = z.infer<typeof Block>;

/** Purchase limit (R2): a maximum per order, or one purchase per buyer account. */
export const Limits = z.union([
  z.object({ maxPerOrder: z.number().int().min(1).max(50) }).strict(),
  z.object({ onePerAccount: z.literal(true) }).strict(),
]);
export type Limits = z.infer<typeof Limits>;

export const isV2 = (m: SeatMap): m is z.infer<typeof SeatMapV2> => 'blocks' in m;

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
    seatMap: SeatMap,
    limits: Limits.optional(),
  })
  .strict()
  .superRefine((ev, ctx) => {
    const groups = isV2(ev.seatMap)
      ? ev.seatMap.blocks.map((b, i) => ({ id: b.id, path: ['seatMap', 'blocks', i], rows: b.kind === 'seated' ? b.rows : [] }))
      : ev.seatMap.sections.map((s, i) => ({ id: s.id, path: ['seatMap', 'sections', i], rows: s.rows }));
    const ids = new Set<string>();
    for (const g of groups) {
      if (ids.has(g.id)) ctx.addIssue({ code: 'custom', path: [...g.path, 'id'], message: 'duplicate block id' });
      ids.add(g.id);
      checkRows(g.rows, g.path, ctx);
    }
  });

type CheckedRow = { label: string; seats: number; gaps?: number[] | undefined; removed?: number[] | undefined };

/**
 * The rules a row's bounds cannot say, for events and for a venue's saved layouts (C10): labels
 * unique in a block, an aisle before the last seat, removed seats inside the row, one seat left.
 */
export function checkRows(rows: CheckedRow[], path: (string | number)[], ctx: z.RefinementCtx): void {
  const labels = new Set<string>();
  rows.forEach((r, j) => {
    const rowPath = [...path, 'rows', j];
    if (labels.has(r.label)) ctx.addIssue({ code: 'custom', path: [...rowPath, 'label'], message: 'duplicate row label' });
    labels.add(r.label);
    if ((r.gaps ?? []).some((n) => n >= r.seats)) {
      ctx.addIssue({ code: 'custom', path: [...rowPath, 'gaps'], message: 'an aisle must follow a seat before the last one' });
    }
    const removed = new Set(r.removed ?? []);
    if ([...removed].some((n) => n > r.seats)) {
      ctx.addIssue({ code: 'custom', path: [...rowPath, 'removed'], message: 'removed seat beyond the row' });
    }
    if (removed.size >= r.seats) {
      ctx.addIssue({ code: 'custom', path: [...rowPath, 'removed'], message: 'a row needs at least one seat' });
    }
  });
}

export type EventCreate = z.infer<typeof EventCreate>;

export const EventStatus = z.enum(['draft', 'published', 'cancelled']);
export type EventStatus = z.infer<typeof EventStatus>;

export interface CatalogEvent extends EventCreate {
  id: string;
  status: EventStatus;
  capacity: number;
  /** The member who created the event: X-User-Id set by the auth sidecar. */
  createdBy: string;
  createdAt: string;
  updatedAt: string;
}

/** Places on sale: seats that exist (removed ones excluded) plus standing capacity. */
export function capacityOf(seatMap: SeatMap): number {
  const rowSeats = (r: { seats: number; removed?: number[] | undefined }) => r.seats - new Set(r.removed ?? []).size;
  if (!isV2(seatMap)) {
    return seatMap.sections.reduce((sum, s) => sum + s.rows.reduce((n, r) => n + rowSeats(r), 0), 0);
  }
  return seatMap.blocks.reduce(
    (sum, b) => sum + (b.kind === 'standing' ? b.capacity : b.rows.reduce((n, r) => n + rowSeats(r), 0)),
    0,
  );
}

export const ListQuery = z
  .object({
    status: EventStatus.optional(),
    limit: z.coerce.number().int().min(1).max(100).default(20),
    cursor: z.string().max(200).optional(),
  })
  .strict();
export type ListQuery = z.infer<typeof ListQuery>;

/** `GET /v1/business/events` (C11): a page of the caller's business's events, every status. */
export const BusinessListQuery = z
  .object({
    limit: z.coerce.number().int().min(1).max(100).default(20),
    cursor: z.string().max(200).optional(),
  })
  .strict();
export type BusinessListQuery = z.infer<typeof BusinessListQuery>;

/** Who calls, from the headers the auth sidecar sets after checking the token. */
export interface Caller {
  userId: string;
  /** The caller's business (X-Business-Id, ADR 0010); absent for non-members. */
  businessId?: string | undefined;
}

/**
 * Whether the caller may change an event: a member of the business that owns it. An event from
 * before businesses (no businessId) stays with the user who created it.
 */
export function owns(ev: { createdBy: string; businessId?: string | undefined }, caller: Caller): boolean {
  return ev.businessId ? ev.businessId === caller.businessId : ev.createdBy === caller.userId;
}

export class ConflictError extends Error {}
export class NotFoundError extends Error {}
export class ForbiddenError extends Error {}
export class InvalidCursorError extends Error {}
