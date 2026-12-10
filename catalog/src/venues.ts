import { randomUUID } from 'node:crypto';
import { z } from 'zod';
import type { Collection, Db, Filter } from 'mongodb';
import { ConflictError, InvalidCursorError, NotFoundError, SeatedRow, blockId, checkRows } from './domain.js';

// The venue library (C10, TicketStudio F3 slice c): a business keeps its venues and their
// saved layouts, and the Studio copies a layout into an event (R9). A saved layout is layout
// v2 without prices: prices belong to an event. A venue belongs to one business; another
// business gets 404, so it cannot learn the venue exists.

const blockName = z.string().trim().min(1).max(80);

const VenueBlock = z.discriminatedUnion('kind', [
  z.object({ kind: z.literal('seated'), id: blockId, name: blockName, rows: z.array(SeatedRow).min(1).max(100) }).strict(),
  z.object({ kind: z.literal('standing'), id: blockId, name: blockName, capacity: z.number().int().min(1).max(100_000) }).strict(),
]);

const VenueLayout = z.object({ id: blockId, name: blockName, blocks: z.array(VenueBlock).min(1).max(50) }).strict();

export const VENUE_LAYOUTS_MAX = 10;

const fields = {
  name: z.string().trim().min(1).max(200),
  address: z.string().trim().min(1).max(200),
  city: z.string().trim().min(1).max(100),
  coordinates: z.object({ lat: z.number().min(-90).max(90), lng: z.number().min(-180).max(180) }).strict().optional(),
  layouts: z.array(VenueLayout).max(VENUE_LAYOUTS_MAX),
};

function layoutRules(v: { layouts: z.infer<typeof VenueLayout>[] }, ctx: z.RefinementCtx): void {
  const layoutIds = new Set<string>();
  v.layouts.forEach((layout, i) => {
    if (layoutIds.has(layout.id)) ctx.addIssue({ code: 'custom', path: ['layouts', i, 'id'], message: 'duplicate layout id' });
    layoutIds.add(layout.id);
    const blockIds = new Set<string>();
    layout.blocks.forEach((block, j) => {
      const path = ['layouts', i, 'blocks', j];
      if (blockIds.has(block.id)) ctx.addIssue({ code: 'custom', path: [...path, 'id'], message: 'duplicate block id' });
      blockIds.add(block.id);
      if (block.kind === 'seated') checkRows(block.rows, path, ctx);
    });
  });
}

/** `POST /v1/business/venues`. */
export const VenueCreate = z.object(fields).strict().superRefine(layoutRules);
export type VenueCreate = z.infer<typeof VenueCreate>;

/** `PUT /v1/business/venues/{id}`: the whole venue and the version it was read at. */
export const VenueUpdate = z.object({ ...fields, version: z.number().int().min(1) }).strict().superRefine(layoutRules);
export type VenueUpdate = z.infer<typeof VenueUpdate>;

export const VenueListQuery = z
  .object({
    limit: z.coerce.number().int().min(1).max(100).default(20),
    cursor: z.string().max(200).optional(),
  })
  .strict();
export type VenueListQuery = z.infer<typeof VenueListQuery>;

export interface Venue extends VenueCreate {
  id: string;
  version: number;
  createdAt: string;
  updatedAt: string;
}

export interface VenuePage {
  items: Venue[];
  nextCursor: string | null;
}

export interface VenuesRepo {
  create(input: VenueCreate, businessId: string): Promise<Venue>;
  /** The venue if it is the business's; null otherwise (404 either way). */
  get(id: string, businessId: string): Promise<Venue | null>;
  /**
   * Replaces the venue if `update.version` is still its version, as one atomic write: of two
   * saves of one version, one wins and the other is a ConflictError. NotFoundError when the
   * venue is not the business's.
   */
  put(id: string, update: VenueUpdate, businessId: string): Promise<Venue>;
  /** The business's venues, the last changed first, by a keyset cursor over (updatedAt, id). */
  list(businessId: string, q: VenueListQuery): Promise<VenuePage>;
}

interface UpdatedCursor {
  u: string;
  i: string;
}

export function encodeVenueCursor(v: Pick<Venue, 'updatedAt' | 'id'>): string {
  return Buffer.from(JSON.stringify({ u: v.updatedAt, i: v.id } satisfies UpdatedCursor)).toString('base64url');
}

export function decodeVenueCursor(raw: string): UpdatedCursor {
  try {
    const c: unknown = JSON.parse(Buffer.from(raw, 'base64url').toString('utf8'));
    if (
      typeof c === 'object' && c !== null &&
      typeof (c as UpdatedCursor).u === 'string' && typeof (c as UpdatedCursor).i === 'string' &&
      !Number.isNaN(Date.parse((c as UpdatedCursor).u))
    ) {
      return c as UpdatedCursor;
    }
  } catch {
    // fall through
  }
  throw new InvalidCursorError('invalid cursor');
}

const notFound = (id: string) => new NotFoundError(`venue ${id} not found`);
const stale = (current: number, sent: number) => new ConflictError(`venue is at version ${current}, not ${sent}`);

interface VenueDoc extends VenueCreate {
  _id: string;
  businessId: string;
  version: number;
  createdAt: Date;
  updatedAt: Date;
}

function fromDoc({ _id, businessId: _, createdAt, updatedAt, ...rest }: VenueDoc): Venue {
  return { ...rest, id: _id, createdAt: createdAt.toISOString(), updatedAt: updatedAt.toISOString() };
}

export class MongoVenuesRepo implements VenuesRepo {
  private readonly venues: Collection<VenueDoc>;

  constructor(db: Db) {
    this.venues = db.collection<VenueDoc>('venues');
  }

  async ensureIndexes(): Promise<void> {
    await this.venues.createIndexes([{ key: { businessId: 1, updatedAt: -1, _id: -1 }, name: 'business_updatedAt' }]);
  }

  async create(input: VenueCreate, businessId: string): Promise<Venue> {
    const now = new Date();
    const doc: VenueDoc = { ...input, _id: randomUUID(), businessId, version: 1, createdAt: now, updatedAt: now };
    await this.venues.insertOne(doc);
    return fromDoc(doc);
  }

  async get(id: string, businessId: string): Promise<Venue | null> {
    const doc = await this.venues.findOne({ _id: id, businessId });
    return doc ? fromDoc(doc) : null;
  }

  async put(id: string, update: VenueUpdate, businessId: string): Promise<Venue> {
    const { version, ...input } = update;
    const updated = await this.venues.findOneAndUpdate(
      { _id: id, businessId, version },
      // $set replaces every field the venue has; an optional one left out is removed.
      { $set: { ...input, version: version + 1, updatedAt: new Date() }, ...(input.coordinates ? {} : { $unset: { coordinates: '' } }) },
      { returnDocument: 'after' },
    );
    if (updated) return fromDoc(updated);
    const current = await this.venues.findOne({ _id: id, businessId }, { projection: { version: 1 } });
    if (!current) throw notFound(id);
    throw stale(current.version, version);
  }

  async list(businessId: string, q: VenueListQuery): Promise<VenuePage> {
    const filter: Filter<VenueDoc> = { businessId };
    if (q.cursor) {
      const c = decodeVenueCursor(q.cursor);
      const at = new Date(c.u);
      filter.$or = [{ updatedAt: { $lt: at } }, { updatedAt: at, _id: { $lt: c.i } }];
    }
    const docs = await this.venues.find(filter).sort({ updatedAt: -1, _id: -1 }).limit(q.limit + 1).toArray();
    const items = docs.slice(0, q.limit).map(fromDoc);
    const last = items.at(-1);
    return { items, nextCursor: docs.length > q.limit && last ? encodeVenueCursor(last) : null };
  }
}

/** In-memory implementation with the same semantics, for unit tests. */
export class MemoryVenuesRepo implements VenuesRepo {
  private readonly byId = new Map<string, Venue & { businessId: string }>();

  async create(input: VenueCreate, businessId: string): Promise<Venue> {
    const now = new Date().toISOString();
    const venue = { ...input, id: randomUUID(), version: 1, createdAt: now, updatedAt: now };
    this.byId.set(venue.id, { ...venue, businessId });
    return venue;
  }

  async get(id: string, businessId: string): Promise<Venue | null> {
    const stored = this.byId.get(id);
    if (!stored || stored.businessId !== businessId) return null;
    const { businessId: _, ...venue } = stored;
    return venue;
  }

  async put(id: string, update: VenueUpdate, businessId: string): Promise<Venue> {
    const current = await this.get(id, businessId);
    if (!current) throw notFound(id);
    const { version, ...input } = update;
    if (current.version !== version) throw stale(current.version, version);
    const venue = { ...input, id, version: version + 1, createdAt: current.createdAt, updatedAt: new Date().toISOString() };
    this.byId.set(id, { ...venue, businessId });
    return venue;
  }

  async list(businessId: string, q: VenueListQuery): Promise<VenuePage> {
    const after = q.cursor ? decodeVenueCursor(q.cursor) : null;
    const sorted = [...this.byId.values()]
      .filter((v) => v.businessId === businessId)
      .sort((a, b) => b.updatedAt.localeCompare(a.updatedAt) || b.id.localeCompare(a.id))
      .filter((v) => !after || v.updatedAt < after.u || (v.updatedAt === after.u && v.id < after.i))
      .map(({ businessId: _, ...v }) => v);
    const items = sorted.slice(0, q.limit);
    const last = items.at(-1);
    return { items, nextCursor: sorted.length > q.limit && last ? encodeVenueCursor(last) : null };
  }
}
