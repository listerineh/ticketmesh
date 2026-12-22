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

/** A published event's layout: every block priced. */
export const SeatMap = z.union([SeatMapV1, SeatMapV2]);
export type SeatMap = z.infer<typeof SeatMap>;
export type SeatMapBlock = z.infer<typeof Block>;

// A draft's layout (F3 slice d): the wizard copies a layout first and prices it at the next
// step, so a v2 block's price may still be missing. Publishing asks for every one.
const DraftBlock = z.discriminatedUnion('kind', [
  SeatedBlock.extend({ priceCents: price.optional() }).strict(),
  StandingBlock.extend({ priceCents: price.optional() }).strict(),
]);
const DraftSeatMapV2 = z.object({ blocks: z.array(DraftBlock).min(1).max(50) }).strict();
export const DraftSeatMap = z.union([SeatMapV1, DraftSeatMapV2]);
export type DraftSeatMap = z.infer<typeof DraftSeatMap>;

/** Purchase limit (R2): a maximum per order, or one purchase per buyer account. */
export const Limits = z.union([
  z.object({ maxPerOrder: z.number().int().min(1).max(50) }).strict(),
  z.object({ onePerAccount: z.literal(true) }).strict(),
]);
export type Limits = z.infer<typeof Limits>;

export const isV2 = <M extends DraftSeatMap>(m: M): m is Extract<M, { blocks: unknown }> => 'blocks' in m;

/** An event's description: plain text, optional (C1, C11; F3 slice d). */
export const DESCRIPTION_MAX = 2000;
const name = z.string().trim().min(1).max(200);
const startsAt = z.iso.datetime({ offset: true });
const description = z.string().trim().max(DESCRIPTION_MAX);
/** A point on the map in WGS 84 degrees: a venue's pin (C10) and its events' (C15, phase 14). */
export const Coordinates = z.object({ lat: z.number().min(-90).max(90), lng: z.number().min(-180).max(180) }).strict();
export type Coordinates = z.infer<typeof Coordinates>;

/** An event's venue: its name, city and, optionally, its pin (C15), locked once published. */
const Venue = z
  .object({ name: z.string().trim().min(1).max(200), city: z.string().trim().min(1).max(100), coordinates: Coordinates.optional() })
  .strict();
/** The business's venue layout a draft's layout was copied from (R9), kept for the record. */
const VenueRef = z.object({ venueId: z.uuid(), layoutId: blockId }).strict();

/** Ids unique across blocks, and each block's rows as `checkRows` wants them. */
function layoutRules(ev: { seatMap?: DraftSeatMap | undefined }, ctx: z.RefinementCtx): void {
  if (!ev.seatMap) return;
  const groups = isV2(ev.seatMap)
    ? ev.seatMap.blocks.map((b, i) => ({ id: b.id, path: ['seatMap', 'blocks', i], rows: b.kind === 'seated' ? b.rows : [] }))
    : ev.seatMap.sections.map((s, i) => ({ id: s.id, path: ['seatMap', 'sections', i], rows: s.rows }));
  const ids = new Set<string>();
  for (const g of groups) {
    if (ids.has(g.id)) ctx.addIssue({ code: 'custom', path: [...g.path, 'id'], message: 'duplicate block id' });
    ids.add(g.id);
    checkRows(g.rows, g.path, ctx);
  }
}

/**
 * `POST /v1/events`: a draft of the caller's business. Since F3 slice d it may be partial: only
 * its details (slug, name, date, currency) are required; the venue, layout, prices and limit
 * come later by `PATCH`, and publishing asks for them. A whole event is a draft too.
 */
export const EventCreate = z
  .object({
    slug: z.string().regex(/^[a-z0-9]+(?:-[a-z0-9]+)*$/, 'kebab-case').max(80),
    name,
    startsAt,
    currency: z.string().regex(/^[A-Z]{3}$/, 'ISO 4217 code'),
    description: description.optional(),
    venue: Venue.optional(),
    venueRef: VenueRef.optional(),
    seatMap: DraftSeatMap.optional(),
    limits: Limits.optional(),
  })
  .strict()
  .superRefine(layoutRules);

/**
 * `PATCH /v1/events/{id}`: a JSON merge patch of a draft's top-level fields, with the version it
 * was read at. `description: null` removes it; the slug and the currency never change.
 */
export const EventPatch = z
  .object({
    version: z.number().int().min(1),
    name: name.optional(),
    startsAt: startsAt.optional(),
    description: description.nullable().optional(),
    venue: Venue.optional(),
    venueRef: VenueRef.optional(),
    seatMap: DraftSeatMap.optional(),
    limits: Limits.optional(),
  })
  .strict()
  .superRefine(layoutRules);
export type EventPatch = z.infer<typeof EventPatch>;

/**
 * What a published event still lets its business change (F3 slice e, SPEC-studio decision 6):
 * its details. The layout, prices and limits made its inventory, so they stay fixed; a cancelled
 * event changes nothing.
 */
export const EDITABLE_AFTER_PUBLISH = ['name', 'startsAt', 'description'] as const;

/** Whether a patch may apply to an event in this status. */
export function patchAllowed(status: EventStatus, patch: EventPatch): boolean {
  if (status === 'draft') return true;
  if (status !== 'published') return false;
  const named = Object.entries(patch).filter(([k, v]) => k !== 'version' && v !== undefined).map(([k]) => k);
  return named.every((k) => (EDITABLE_AFTER_PUBLISH as readonly string[]).includes(k));
}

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
  /** Goes up by one on every change (PATCH, publish); events from before slice d read as 1. */
  version: number;
  /** Only on a cancelled event (C23): when, and the reason buyers read. */
  cancellation?: { at: string; reason: string } | undefined;
  capacity: number;
  /** The member who created the event: X-User-Id set by the auth sidecar. */
  createdBy: string;
  createdAt: string;
  updatedAt: string;
}

/** Places on sale: seats that exist (removed ones excluded) plus standing capacity; 0 with no layout. */
export function capacityOf(seatMap: DraftSeatMap | undefined): number {
  if (!seatMap) return 0;
  const rowSeats = (r: { seats: number; removed?: number[] | undefined }) => r.seats - new Set(r.removed ?? []).size;
  if (!isV2(seatMap)) {
    return seatMap.sections.reduce((sum, s) => sum + s.rows.reduce((n, r) => n + rowSeats(r), 0), 0);
  }
  return seatMap.blocks.reduce(
    (sum, b) => sum + (b.kind === 'standing' ? b.capacity : b.rows.reduce((n, r) => n + rowSeats(r), 0)),
    0,
  );
}

/**
 * The key a city is listed by (C12, C13): accents removed, lower case, spaces collapsed and
 * trimmed, so "Bogotá" and " BOGOTA " are one city. Stored on every event with a venue
 * (`cityKey`, never shown). TicketStudio has the same function (src/lib/discovery/city-key.ts)
 * and the same test cases: keep them in step.
 */
export const cityKey = (city: string): string =>
  city.normalize('NFD').replace(/\p{M}/gu, '').toLowerCase().replace(/\s+/g, ' ').trim();

/** How long after it starts an event stays in the public lists (C12, C13). */
export const LISTED_AFTER_START_HOURS = 3;

/** Where the public lists start when the query gives no `from`: now minus 3 hours. */
export const windowStart = (now: Date): Date => new Date(now.getTime() - LISTED_AFTER_START_HOURS * 3_600_000);

/**
 * `GET /v1/events` (C12): published events (drafts never show) that start at `from` or later,
 * now minus 3 hours by default, of one city when `city` is given (compared by its key).
 */
export const ListQuery = z
  .object({
    status: EventStatus.optional(),
    city: z.string().trim().min(1).max(100).optional(),
    from: startsAt.optional(),
    limit: z.coerce.number().int().min(1).max(100).default(20),
    cursor: z.string().max(200).optional(),
  })
  .strict();
export type ListQuery = z.infer<typeof ListQuery>;

/** `GET /v1/events/cities` (C13): a city with upcoming published events. */
export interface City {
  key: string;
  /** As its soonest upcoming event writes it. */
  name: string;
  events: number;
  /** The mean of its upcoming events' pins, to 5 decimals; absent when none has one (C15). */
  center?: Coordinates;
}

/** A city's centre (C13, C15): the plain mean of its events' pins, which lie a few km apart. */
export function centerOf(pins: Coordinates[]): Coordinates | undefined {
  if (!pins.length) return undefined;
  const round5 = (n: number) => Math.round(n * 1e5) / 1e5;
  const sum = pins.reduce((s, p) => ({ lat: s.lat + p.lat, lng: s.lng + p.lng }), { lat: 0, lng: 0 });
  return { lat: round5(sum.lat / pins.length), lng: round5(sum.lng / pins.length) };
}

/**
 * C14's limits (TicketStudio F4 slice c): the radius in km, 1 to 100, 25 by default; pages of 20
 * by offset over the 100 nearest at most, since a distance order has no stable cursor.
 */
export const NEAR = { radiusKm: { min: 1, max: 100, default: 25 }, page: 20, results: 100 } as const;

/** `GET /v1/events/near` (C14): a point, a radius and an offset. */
export const NearQuery = z
  .object({
    lat: z.coerce.number().min(-90).max(90),
    lng: z.coerce.number().min(-180).max(180),
    radiusKm: z.coerce.number().min(NEAR.radiusKm.min).max(NEAR.radiusKm.max).default(NEAR.radiusKm.default),
    offset: z.coerce.number().int().min(0).max(NEAR.results - 1).default(0),
  })
  .strict();
export type NearQuery = z.infer<typeof NearQuery>;

/** A published event with a pin, and how far it is from the asked point, in whole metres (C14). */
export type NearEvent = CatalogEvent & { distanceMetres: number };

/** A page of C14, nearest first; `nextOffset` is absent on the last page. */
export interface NearPage {
  items: NearEvent[];
  nextOffset?: number;
}

/** The Earth's radius `$geoNear` uses for GeoJSON points, so both repos measure alike. */
const EARTH_RADIUS_METRES = 6_378_100;

/** The great-circle distance between two points, in whole metres (haversine). */
export function metresBetween(a: Coordinates, b: Coordinates): number {
  const rad = (deg: number) => (deg * Math.PI) / 180;
  const h = Math.sin(rad(b.lat - a.lat) / 2) ** 2 + Math.cos(rad(a.lat)) * Math.cos(rad(b.lat)) * Math.sin(rad(b.lng - a.lng) / 2) ** 2;
  return Math.round(2 * EARTH_RADIUS_METRES * Math.asin(Math.min(1, Math.sqrt(h))));
}

/** A page of C14 from the events within reach, already sorted and cut to the 100 nearest. */
export function nearPage(nearest: NearEvent[], offset: number): NearPage {
  const items = nearest.slice(offset, offset + NEAR.page);
  const next = offset + NEAR.page;
  return next < nearest.length ? { items, nextOffset: next } : { items };
}

/** `GET /v1/business/events` (C11): a page of the caller's business's events, every status. */
export const BusinessListQuery = z
  .object({
    limit: z.coerce.number().int().min(1).max(100).default(20),
    cursor: z.string().max(200).optional(),
  })
  .strict();
export type BusinessListQuery = z.infer<typeof BusinessListQuery>;

/** A query parameter left blank by a form is no filter (C21). */
const blankIsAbsent = (v: unknown) => (v === '' ? undefined : v);

/**
 * `GET /v1/admin/events` (C21, F6 slice b): every event, by its date, latest first. `q` matches
 * the name, case and accents ignored, as plain text (never a pattern from the caller).
 */
export const AdminListQuery = z
  .object({
    status: z.preprocess(blankIsAbsent, EventStatus.optional()),
    business: z.preprocess(blankIsAbsent, z.string().uuid().optional()),
    q: z.preprocess(
      (v) => (typeof v === 'string' ? blankIsAbsent(v.trim()) : v),
      z.string().min(1).max(80).optional(),
    ),
    limit: z.coerce.number().int().min(1).max(100).default(20),
    cursor: z.string().max(200).optional(),
  })
  .strict();
export type AdminListQuery = z.infer<typeof AdminListQuery>;

/** C22's body: why the event comes off sale, 1 to 500 characters once trimmed. */
export const UnpublishInput = z.object({ reason: z.string().trim().min(1).max(500) }).strict();
export type UnpublishInput = z.infer<typeof UnpublishInput>;

/** C23's body: the same shape, but buyers read this reason. */
export const CancelInput = UnpublishInput;

/** Who did it, from the identity headers the sidecar sets from the token (`sub`, `email`). */
export interface Actor {
  id: string;
  email: string;
}

/** A C24 row. Append-only: written in the transaction of the action it records. */
export interface AuditEntry {
  id: string;
  at: string;
  actor: Actor;
  action: 'event.unpublished' | 'event.cancelled';
  target: { kind: 'event'; id: string; name: string; businessId: string };
  reason: string;
}

/** C24's query: by event or business (a blank is no filter), newest first, by cursor. */
export const AuditQuery = z
  .object({
    event: z.preprocess(blankIsAbsent, z.string().uuid().optional()),
    business: z.preprocess(blankIsAbsent, z.string().uuid().optional()),
    limit: z.coerce.number().int().min(1).max(100).default(50),
    cursor: z.string().max(200).optional(),
  })
  .strict();
export type AuditQuery = z.infer<typeof AuditQuery>;

/** C21's row: the event as C11 shows it, plus the business that owns it. */
export type AdminEvent = CatalogEvent & { businessId: string };

const ACCENTED: Record<string, string> = {
  a: 'aáàâäãAÁÀÂÄÃ',
  e: 'eéèêëEÉÈÊË',
  i: 'iíìîïIÍÌÎÏ',
  o: 'oóòôöõOÓÒÔÖÕ',
  u: 'uúùûüUÚÙÛÜ',
  n: 'nñNÑ',
  c: 'cçCÇ',
};

/**
 * C21's name search as a regular expression source: the query folded to plain letters, every
 * other character escaped, each letter that has accented forms a class of them. Used with the
 * `i` flag; MongoDB and JavaScript read it alike, and no index or stored copy is needed.
 */
export function nameSearch(q: string): string {
  const plain = q.normalize('NFD').replace(/\p{Diacritic}/gu, '').toLowerCase();
  return [...plain]
    .map((ch) => (ACCENTED[ch] ? `[${ACCENTED[ch]}]` : ch.replace(/[.*+?^${}()|[\]\\/-]/g, '\\$&')))
    .join('');
}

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

/** What publishing still needs (422 `event_incomplete`, `details.missing`). */
export type DraftPart = 'venue' | 'seatMap' | 'prices' | 'limits';

export function missingParts(ev: Pick<CatalogEvent, 'venue' | 'seatMap' | 'limits'>): DraftPart[] {
  const missing: DraftPart[] = [];
  if (!ev.venue) missing.push('venue');
  if (!ev.seatMap) missing.push('seatMap');
  else if (isV2(ev.seatMap) && ev.seatMap.blocks.some((b) => b.priceCents === undefined)) missing.push('prices');
  if (!ev.limits) missing.push('limits');
  return missing;
}

export class ConflictError extends Error {}
/** 409 `version_conflict`: the draft changed since the caller read it. */
export class VersionConflictError extends Error {}
/** 409 `event_not_draft`: a published event's layout, prices and limits are fixed; a cancelled one's everything. */
export class NotDraftError extends Error {}
/** 422 `event_incomplete`: publishing a draft that still misses parts. */
export class IncompleteError extends Error {
  constructor(readonly missing: DraftPart[]) {
    super(`the event still needs: ${missing.join(', ')}`);
  }
}
export class NotFoundError extends Error {}
export class ForbiddenError extends Error {}
export class InvalidCursorError extends Error {}
/** 409 `event_not_published`: only a published event comes off sale (C22). */
export class NotPublishedError extends Error {}
/** 409 `event_not_cancellable`: a draft that was never on sale has nothing to cancel (C23). */
export class NotCancellableError extends Error {}
