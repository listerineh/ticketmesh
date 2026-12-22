import { randomUUID } from 'node:crypto';
import { MongoServerError, type ClientSession, type Collection, type Db, type Filter, type MongoClient } from 'mongodb';
import {
  type AdminEvent,
  type AdminListQuery,
  nameSearch,
  type CatalogEvent,
  type EventStatus,
  type EventCreate,
  type EventPatch,
  type ListQuery,
  type BusinessListQuery,
  ConflictError,
  ForbiddenError,
  IncompleteError,
  NotDraftError,
  patchAllowed,
  VersionConflictError,
  missingParts,
  owns,
  type Caller,
  InvalidCursorError,
  NotCancellableError,
  NotPublishedError,
  type Actor,
  type AuditEntry,
  type AuditQuery,
  NotFoundError,
  capacityOf,
  type City,
  type Coordinates,
  NEAR,
  type NearEvent,
  type NearPage,
  type NearQuery,
  metresBetween,
  nearPage,
  centerOf,
  cityKey,
  windowStart,
} from './domain.js';
import {
  EVENT_CANCELLED_SUBJECT,
  EVENT_PUBLISHED_SUBJECT,
  EVENT_UNPUBLISHED_SUBJECT,
  buildCancelledEnvelope,
  buildPublishedEnvelope,
  buildUnpublishedEnvelope,
} from './events.js';
import { type OutboxDoc, newOutboxDoc } from './outbox.js';

export interface Page {
  items: CatalogEvent[];
  nextCursor: string | null;
}

export interface EventsRepo {
  /** The event belongs to the caller's business (ADR 0010). */
  create(input: EventCreate, caller: Caller): Promise<CatalogEvent>;
  get(id: string): Promise<CatalogEvent | null>;
  /** The public URL is /events/{slug}; slugs are unique (index slug_unique). */
  getBySlug(slug: string): Promise<CatalogEvent | null>;
  /**
   * The public list (C12): published events only, and any other `status` is an empty page; those that
   * start at `q.from` or later (now minus 3 hours by default), of `q.city` by its key, soonest
   * first.
   */
  list(q: ListQuery, now?: Date): Promise<Page>;
  /** The cities with upcoming published events, most events first, then by key (C13). */
  cities(now?: Date): Promise<{ items: City[] }>;
  /**
   * Published events with a pin within `q.radiusKm` of the point, from now minus 3 hours, nearest
   * first (then soonest, then by id), 20 from `q.offset` over the 100 nearest at most (C14).
   */
  near(q: NearQuery, now?: Date): Promise<NearPage>;
  /** A business's events in every status, newest first (C11), by its own keyset cursor. */
  listByBusiness(businessId: string, q: BusinessListQuery): Promise<Page>;
  /** One event of the caller's business, any status (C11); null when it is not theirs (404). */
  getMine(id: string, caller: Caller): Promise<CatalogEvent | null>;
  /**
   * A merge patch of an event of the caller's business at the version it was read at, as one
   * atomic write: of two patches of one version, one wins and the other is VersionConflictError.
   * A draft takes any field; a published event only its details (EDITABLE_AFTER_PUBLISH).
   * NotFoundError when not theirs, NotDraftError for anything else once published or cancelled.
   */
  patch(id: string, patch: EventPatch, caller: Caller): Promise<CatalogEvent>;
  /**
   * draft -> published, by a member of the owning business only, once nothing is missing
   * (IncompleteError), and queues the integration event in the outbox in the same transaction.
   */
  publish(id: string, caller: Caller, traceparent?: string): Promise<CatalogEvent>;
  /**
   * Every event of every business, in any status, by its date, latest first (ties by id), with
   * its business (C21, F6 slice b); by the startsAt cursor, read backwards.
   */
  adminList(q: AdminListQuery): Promise<{ items: AdminEvent[]; nextCursor: string | null }>;
  /** One event with its business, any status (C21); null when unknown. */
  adminGet(id: string): Promise<AdminEvent | null>;
  /**
   * published -> draft by an admin (C22): the status with the version bumped, the audit row (C24)
   * and the outbox message `catalog.event.unpublished`, in one transaction. NotFoundError when
   * unknown, NotPublishedError when not published.
   */
  unpublish(id: string, actor: Actor, reason: string, traceparent?: string): Promise<AdminEvent>;
  /**
   * Cancelled for good by an admin (C23): the status with `cancellation`, the audit row (C24) and
   * the outbox message `catalog.event.cancelled`, in one transaction. From published, or from a
   * draft that was unpublished (its audit log says so; it may have paid orders); any other draft
   * is NotCancellableError. An event already cancelled is answered as it is, writing nothing.
   */
  cancel(id: string, actor: Actor, reason: string, traceparent?: string): Promise<AdminEvent>;
  /** C24: the audit log, newest first (ties by id), by event or business, by its own cursor. */
  auditList(q: AuditQuery): Promise<{ items: AuditEntry[]; nextCursor: string | null }>;
}

/** A C24 row as stored: `_id` and a Date for `at`. */
type AuditDoc = Omit<AuditEntry, 'id' | 'at'> & { _id: string; at: Date };

const auditFromDoc = ({ _id, at, ...rest }: AuditDoc): AuditEntry => ({ id: _id, at: at.toISOString(), ...rest });
const auditCursor = (e: AuditEntry) => encodeCreatedCursor({ createdAt: e.at, id: e.id });
const NOT_CANCELLABLE = () => new NotCancellableError('event is a draft that was never published');

/** What an admin's action changes, and the message it sends (C22, C23). */
interface AdminChange {
  set: { status: EventStatus; cancellation?: { reason: string } };
  action: AuditEntry['action'];
  subject: string;
  envelope(ev: AdminEvent, now: Date): { id: string };
}
const UNPUBLISH: AdminChange = {
  set: { status: 'draft' },
  action: 'event.unpublished',
  subject: EVENT_UNPUBLISHED_SUBJECT,
  envelope: (ev, now) => buildUnpublishedEnvelope(ev, ev.businessId, now),
};
const cancelFor = (reason: string): AdminChange => ({
  set: { status: 'cancelled', cancellation: { reason } },
  action: 'event.cancelled',
  subject: EVENT_CANCELLED_SUBJECT,
  envelope: (ev, now) => buildCancelledEnvelope(ev, ev.businessId, reason, now),
});
const NOT_PUBLISHED = (status: string) => new NotPublishedError(`event is ${status}, not published`);

// Keyset cursor over (startsAt, id): stable under concurrent inserts and
// O(limit) per page, unlike skip/offset.
interface Cursor {
  s: string;
  i: string;
}

export function encodeCursor(ev: Pick<CatalogEvent, 'startsAt' | 'id'>): string {
  return Buffer.from(JSON.stringify({ s: ev.startsAt, i: ev.id } satisfies Cursor)).toString('base64url');
}

export function decodeCursor(raw: string): Cursor {
  try {
    const c: unknown = JSON.parse(Buffer.from(raw, 'base64url').toString('utf8'));
    if (
      typeof c === 'object' && c !== null &&
      typeof (c as Cursor).s === 'string' && typeof (c as Cursor).i === 'string' &&
      !Number.isNaN(Date.parse((c as Cursor).s))
    ) {
      return c as Cursor;
    }
  } catch {
    // fall through
  }
  throw new InvalidCursorError('invalid cursor');
}

// The business list's keyset cursor runs over (createdAt, id), newest first: an event created
// between two pages belongs to page one, so it neither repeats nor shifts page two.
interface CreatedCursor {
  c: string;
  i: string;
}

export function encodeCreatedCursor(ev: Pick<CatalogEvent, 'createdAt' | 'id'>): string {
  return Buffer.from(JSON.stringify({ c: ev.createdAt, i: ev.id } satisfies CreatedCursor)).toString('base64url');
}

export function decodeCreatedCursor(raw: string): CreatedCursor {
  try {
    const c: unknown = JSON.parse(Buffer.from(raw, 'base64url').toString('utf8'));
    if (
      typeof c === 'object' && c !== null &&
      typeof (c as CreatedCursor).c === 'string' && typeof (c as CreatedCursor).i === 'string' &&
      !Number.isNaN(Date.parse((c as CreatedCursor).c))
    ) {
      return c as CreatedCursor;
    }
  } catch {
    // fall through
  }
  throw new InvalidCursorError('invalid cursor');
}

const EMPTY: Page = { items: [], nextCursor: null };

/** A pin as GeoJSON, longitude first, as MongoDB's `2dsphere` index wants it (slice c). */
interface GeoPoint {
  type: 'Point';
  coordinates: [number, number];
}

/**
 * An event as stored: the public shape plus what the API does not show, the owning business, the
 * key of its venue's city (C12) and its venue's pin as GeoJSON (`location`, C15), so that slice
 * (c)'s distance index needs no migration.
 */
type StoredEvent = CatalogEvent & { businessId?: string; cityKey?: string; location?: GeoPoint };

/** What catalog keeps beside an event's venue: its city key, and its pin as GeoJSON if it has one. */
function derivedOf(venue: { city: string; coordinates?: Coordinates | undefined } | undefined) {
  if (!venue) return {};
  const { coordinates: c } = venue;
  return { cityKey: cityKey(venue.city), ...(c ? { location: { type: 'Point' as const, coordinates: [c.lng, c.lat] as [number, number] } } : {}) };
}

/** A city of C13 with its centre, when any of its events has a pin. */
function withCenter(city: City, pins: Coordinates[]): City {
  const center = centerOf(pins);
  return center ? { ...city, center } : city;
}

/** Where a list starts: the query's `from`, or now minus 3 hours. */
const listFrom = (q: ListQuery, now: Date) => (q.from ? new Date(q.from) : windowStart(now));

const NOT_OWNER = 'only a member of the business that owns the event can publish it';

function build(input: EventCreate, caller: Caller, now: Date): StoredEvent {
  return {
    ...input,
    // Normalise to UTC so the same instant always sorts the same way.
    startsAt: new Date(input.startsAt).toISOString(),
    id: randomUUID(),
    status: 'draft',
    version: 1,
    capacity: capacityOf(input.seatMap),
    createdBy: caller.userId,
    ...(caller.businessId ? { businessId: caller.businessId } : {}),
    ...derivedOf(input.venue),
    createdAt: now.toISOString(),
    updatedAt: now.toISOString(),
  };
}

/** The public shape: the owning business and the city key stay inside catalog. */
function shown({ businessId: _, cityKey: _k, location: _l, ...ev }: StoredEvent): CatalogEvent {
  return ev;
}

interface EventDoc extends Omit<StoredEvent, 'id' | 'startsAt' | 'createdAt' | 'updatedAt' | 'version'> {
  _id: string;
  version?: number;
  startsAt: Date;
  createdAt: Date;
  updatedAt: Date;
}

function fromDoc({ _id, startsAt, createdAt, updatedAt, businessId: _, cityKey: _k, location: _l, version, ...rest }: EventDoc): CatalogEvent {
  return {
    ...rest,
    id: _id,
    // An event stored before F3 slice d has no version: it reads as 1.
    version: version ?? 1,
    startsAt: startsAt.toISOString(),
    createdAt: createdAt.toISOString(),
    updatedAt: updatedAt.toISOString(),
  };
}

/** C21's row: what C11 shows, plus the owning business. */
function adminFromDoc(doc: EventDoc): AdminEvent {
  return { ...fromDoc(doc), businessId: doc.businessId! };
}

const NOT_FOUND = (id: string) => new NotFoundError(`event ${id} not found`);
const STALE = (current: number, sent: number) => new VersionConflictError(`event is at version ${current}, not ${sent}`);
const NOT_DRAFT = (status: string) =>
  new NotDraftError(
    status === 'published'
      ? 'event is published; only its name, startsAt and description change'
      : `event is ${status}; nothing changes`,
  );

/** The draft after a merge patch: set what the patch names, remove what it nulls. */
function patched<T extends Omit<CatalogEvent, 'id'>>(ev: T, patch: EventPatch, now: Date): T {
  const { version: _, description, ...fields } = patch;
  const next: T = { ...ev, ...Object.fromEntries(Object.entries(fields).filter(([, v]) => v !== undefined)) };
  if (fields.startsAt) next.startsAt = new Date(fields.startsAt).toISOString();
  if (description === null) delete next.description;
  else if (description !== undefined) next.description = description;
  next.capacity = capacityOf(next.seatMap);
  next.version = ev.version + 1;
  next.updatedAt = now.toISOString();
  return next;
}

/** A filter on the version read: an event from before slice d has none and reads as 1. */
const atVersion = (v: number): Filter<EventDoc> =>
  v === 1 ? { $or: [{ version: 1 }, { version: { $exists: false } }] } : { version: v };

export class MongoEventsRepo implements EventsRepo {
  private readonly events: Collection<EventDoc>;
  private readonly outbox: Collection<OutboxDoc>;
  private readonly audit: Collection<AuditDoc>;

  constructor(
    private readonly db: Db,
    private readonly client: MongoClient,
  ) {
    this.events = db.collection<EventDoc>('events');
    this.outbox = db.collection<OutboxDoc>('outbox');
    this.audit = db.collection<AuditDoc>('audit');
  }

  async ensureIndexes(): Promise<void> {
    await this.events.createIndexes([
      { key: { slug: 1 }, name: 'slug_unique', unique: true },
      { key: { status: 1, startsAt: 1, _id: 1 }, name: 'status_startsAt' },
      { key: { startsAt: 1, _id: 1 }, name: 'startsAt' },
      { key: { businessId: 1, createdAt: -1, _id: -1 }, name: 'business_createdAt' },
      // C21 (F6 slice b): one business's events by date, latest first; every business's use `startsAt`.
      { key: { businessId: 1, startsAt: -1, _id: -1 }, name: 'business_startsAt' },
      { key: { status: 1, cityKey: 1, startsAt: 1, _id: 1 }, name: 'status_city_startsAt' },
      // C14: events without a pin have no `location` and stay out of the index (2dsphere v2+).
      { key: { location: '2dsphere' }, name: 'location_2dsphere' },
    ]);
    // C24: newest first, and newest first for one event or one business.
    await this.audit.createIndexes([
      { key: { at: -1, _id: -1 }, name: 'at' },
      { key: { 'target.id': 1, at: -1, _id: -1 }, name: 'target_at' },
      { key: { 'target.businessId': 1, at: -1, _id: -1 }, name: 'business_at' },
    ]);
  }

  /**
   * Stores the city key on events saved before C12 (F4 slice a): only those with a venue and no
   * key, so a second run updates nothing. Returns how many it updated.
   */
  async backfillCityKeys(): Promise<number> {
    const ops = [];
    for await (const doc of this.events.find(
      { 'venue.city': { $exists: true }, cityKey: { $exists: false } },
      { projection: { 'venue.city': 1 } },
    )) {
      if (doc.venue) ops.push({ updateOne: { filter: { _id: doc._id, cityKey: { $exists: false } }, update: { $set: { cityKey: cityKey(doc.venue.city) } } } });
    }
    if (!ops.length) return 0;
    return (await this.events.bulkWrite(ops, { ordered: false })).modifiedCount;
  }

  async ping(): Promise<void> {
    await this.db.command({ ping: 1 });
  }

  async create(input: EventCreate, caller: Caller): Promise<CatalogEvent> {
    const ev = build(input, caller, new Date());
    const { id, startsAt, createdAt, updatedAt, ...rest } = ev;
    try {
      await this.events.insertOne({ ...rest, _id: id, startsAt: new Date(startsAt), createdAt: new Date(createdAt), updatedAt: new Date(updatedAt) });
    } catch (err) {
      if (err instanceof MongoServerError && err.code === 11000) {
        throw new ConflictError(`slug "${input.slug}" already exists`);
      }
      throw err;
    }
    return shown(ev);
  }

  async get(id: string): Promise<CatalogEvent | null> {
    const doc = await this.events.findOne({ _id: id });
    return doc ? fromDoc(doc) : null;
  }

  async getBySlug(slug: string): Promise<CatalogEvent | null> {
    const doc = await this.events.findOne({ slug });
    return doc ? fromDoc(doc) : null;
  }

  async list(q: ListQuery, now = new Date()): Promise<Page> {
    if (q.status && q.status !== 'published') return EMPTY;
    const conditions: Filter<EventDoc>[] = [{ status: 'published' }, { startsAt: { $gte: listFrom(q, now) } }];
    if (q.city) conditions.push({ cityKey: cityKey(q.city) });
    if (q.cursor) {
      const c = decodeCursor(q.cursor);
      const s = new Date(c.s);
      conditions.push({ $or: [{ startsAt: { $gt: s } }, { startsAt: s, _id: { $gt: c.i } }] });
    }
    const filter: Filter<EventDoc> = { $and: conditions };
    const docs = await this.events.find(filter).sort({ startsAt: 1, _id: 1 }).limit(q.limit + 1).toArray();
    const items = docs.slice(0, q.limit).map(fromDoc);
    const last = items.at(-1);
    return { items, nextCursor: docs.length > q.limit && last ? encodeCursor(last) : null };
  }

  async cities(now = new Date()): Promise<{ items: City[] }> {
    // $avg leaves out the events without a pin, and is null when none has one.
    const groups = await this.events
      .aggregate<City & { lat: number | null; lng: number | null }>([
        { $match: { status: 'published', startsAt: { $gte: windowStart(now) }, cityKey: { $exists: true } } },
        { $sort: { startsAt: 1, _id: 1 } },
        {
          $group: {
            _id: '$cityKey',
            name: { $first: '$venue.city' },
            events: { $sum: 1 },
            lat: { $avg: '$venue.coordinates.lat' },
            lng: { $avg: '$venue.coordinates.lng' },
          },
        },
        { $sort: { events: -1, _id: 1 } },
        { $project: { _id: 0, key: '$_id', name: 1, events: 1, lat: 1, lng: 1 } },
      ])
      .toArray();
    // The mean of one point is that point: centerOf only rounds it, as the in-memory repo does.
    return { items: groups.map(({ lat, lng, ...city }) => withCenter(city, lat === null || lng === null ? [] : [{ lat, lng }])) };
  }

  async near(q: NearQuery, now = new Date()): Promise<NearPage> {
    // $geoNear measures on a sphere of 6,378,100 m; rounding before the sort keeps the order the
    // one the client sees, ties broken by start and id as the in-memory repo does.
    const docs = await this.events
      .aggregate<EventDoc & { distanceMetres: number }>([
        {
          $geoNear: {
            near: { type: 'Point', coordinates: [q.lng, q.lat] },
            key: 'location',
            distanceField: 'distanceMetres',
            maxDistance: q.radiusKm * 1000,
            spherical: true,
            query: { status: 'published', startsAt: { $gte: windowStart(now) } },
          },
        },
        { $set: { distanceMetres: { $round: ['$distanceMetres', 0] } } },
        { $sort: { distanceMetres: 1, startsAt: 1, _id: 1 } },
        { $limit: NEAR.results },
      ])
      .toArray();
    return nearPage(
      docs.map(({ distanceMetres, ...doc }) => ({ ...fromDoc(doc), distanceMetres: Math.round(distanceMetres) })),
      q.offset,
    );
  }

  async listByBusiness(businessId: string, q: BusinessListQuery): Promise<Page> {
    const filter: Filter<EventDoc> = { businessId };
    if (q.cursor) {
      const c = decodeCreatedCursor(q.cursor);
      const at = new Date(c.c);
      filter.$or = [{ createdAt: { $lt: at } }, { createdAt: at, _id: { $lt: c.i } }];
    }
    const docs = await this.events.find(filter).sort({ createdAt: -1, _id: -1 }).limit(q.limit + 1).toArray();
    const items = docs.slice(0, q.limit).map(fromDoc);
    const last = items.at(-1);
    return { items, nextCursor: docs.length > q.limit && last ? encodeCreatedCursor(last) : null };
  }

  async getMine(id: string, caller: Caller): Promise<CatalogEvent | null> {
    const doc = await this.events.findOne({ _id: id });
    return doc && owns(doc, caller) ? fromDoc(doc) : null;
  }

  async patch(id: string, patch: EventPatch, caller: Caller): Promise<CatalogEvent> {
    const doc = await this.events.findOne({ _id: id });
    if (!doc || !owns(doc, caller)) throw NOT_FOUND(id);
    if (!patchAllowed(doc.status, patch)) throw NOT_DRAFT(doc.status);
    const read = fromDoc(doc);
    if (read.version !== patch.version) throw STALE(read.version, patch.version);
    const { id: _, createdAt: _c, startsAt, updatedAt, ...rest } = patched(read, patch, new Date());
    // A venue without a pin removes the pin's GeoJSON copy too; `description: null` removes it.
    const gone = {
      ...(patch.description === null ? { description: '' as const } : {}),
      ...(patch.venue && !patch.venue.coordinates ? { location: '' as const } : {}),
    };
    const unset = Object.keys(gone).length ? { $unset: gone } : {};
    const updated = await this.events.findOneAndUpdate(
      { _id: id, status: doc.status, ...atVersion(patch.version) },
      { $set: { ...rest, ...derivedOf(patch.venue), startsAt: new Date(startsAt), updatedAt: new Date(updatedAt) }, ...unset },
      { returnDocument: 'after' },
    );
    if (updated) return fromDoc(updated);
    // Another write won between the read and this one: say which.
    const now = await this.events.findOne({ _id: id });
    if (!now) throw NOT_FOUND(id);
    if (!patchAllowed(now.status, patch)) throw NOT_DRAFT(now.status);
    throw STALE(now.version ?? 1, patch.version);
  }

  async adminList(q: AdminListQuery): Promise<{ items: AdminEvent[]; nextCursor: string | null }> {
    // Events from before ADR 0010 have no business and are not listed: C21's row names one.
    const filter: Filter<EventDoc> = { businessId: q.business ?? { $exists: true } };
    if (q.status) filter.status = q.status;
    if (q.q) filter.name = { $regex: nameSearch(q.q), $options: 'i' };
    if (q.cursor) {
      const c = decodeCursor(q.cursor);
      const at = new Date(c.s);
      filter.$or = [{ startsAt: { $lt: at } }, { startsAt: at, _id: { $lt: c.i } }];
    }
    const docs = await this.events.find(filter).sort({ startsAt: -1, _id: -1 }).limit(q.limit + 1).toArray();
    const items = docs.slice(0, q.limit).map(adminFromDoc);
    const last = items.at(-1);
    return { items, nextCursor: docs.length > q.limit && last ? encodeCursor(last) : null };
  }

  async adminGet(id: string): Promise<AdminEvent | null> {
    const doc = await this.events.findOne({ _id: id, businessId: { $exists: true } });
    return doc ? adminFromDoc(doc) : null;
  }

  unpublish(id: string, actor: Actor, reason: string, traceparent?: string): Promise<AdminEvent> {
    return this.adminAct(id, actor, reason, traceparent, async (doc) => {
      if (doc.status !== 'published') throw NOT_PUBLISHED(doc.status);
      return UNPUBLISH;
    });
  }

  cancel(id: string, actor: Actor, reason: string, traceparent?: string): Promise<AdminEvent> {
    return this.adminAct(id, actor, reason, traceparent, async (doc, session) => {
      if (doc.status === 'cancelled') return null;
      if (doc.status === 'draft') {
        const wasOnSale = await this.audit.findOne({ 'target.id': id, action: 'event.unpublished' }, { session, projection: { _id: 1 } });
        if (!wasOnSale) throw NOT_CANCELLABLE();
      }
      return cancelFor(reason);
    });
  }

  /**
   * One admin action in one transaction: the event's new status with its version bumped, the audit
   * row and the outbox message. `decide` reads the event and says what to change, throws, or
   * answers null to leave it as it is. As publish: a write conflict with a concurrent change
   * retries the callback, which then decides again on the event as it is now.
   */
  private async adminAct(
    id: string,
    actor: Actor,
    reason: string,
    traceparent: string | undefined,
    decide: (doc: EventDoc, session: ClientSession) => Promise<AdminChange | null>,
  ): Promise<AdminEvent> {
    const session = this.client.startSession();
    try {
      let result: AdminEvent | undefined;
      await session.withTransaction(async () => {
        const doc = await this.events.findOne({ _id: id, businessId: { $exists: true } }, { session });
        if (!doc) throw NOT_FOUND(id);
        const change = await decide(doc, session);
        if (!change) {
          result = adminFromDoc(doc);
          return;
        }
        const now = new Date();
        const version = doc.version ?? 1;
        const { status, cancellation } = change.set;
        const updated = await this.events.findOneAndUpdate(
          { _id: id, status: doc.status, ...atVersion(version) },
          { $set: { status, version: version + 1, updatedAt: now, ...(cancellation ? { cancellation: { at: now.toISOString(), ...cancellation } } : {}) } },
          { session, returnDocument: 'after' },
        );
        if (!updated) throw new ConflictError('event changed meanwhile; read it again');
        const ev = adminFromDoc(updated);
        await this.audit.insertOne(
          { _id: randomUUID(), at: now, actor, action: change.action, target: { kind: 'event', id, name: ev.name, businessId: ev.businessId }, reason },
          { session },
        );
        const envelope = change.envelope(ev, now);
        await this.outbox.insertOne(newOutboxDoc(change.subject, envelope.id, envelope, traceparent, now), { session });
        result = ev;
      });
      if (!result) throw new Error('admin action committed without a result');
      return result;
    } finally {
      await session.endSession();
    }
  }

  async auditList(q: AuditQuery): Promise<{ items: AuditEntry[]; nextCursor: string | null }> {
    const filter: Filter<AuditDoc> = {};
    if (q.event) filter['target.id'] = q.event;
    if (q.business) filter['target.businessId'] = q.business;
    if (q.cursor) {
      const c = decodeCreatedCursor(q.cursor);
      const at = new Date(c.c);
      filter.$or = [{ at: { $lt: at } }, { at, _id: { $lt: c.i } }];
    }
    const docs = await this.audit.find(filter).sort({ at: -1, _id: -1 }).limit(q.limit + 1).toArray();
    const items = docs.slice(0, q.limit).map(auditFromDoc);
    const last = items.at(-1);
    return { items, nextCursor: docs.length > q.limit && last ? auditCursor(last) : null };
  }

  async publish(id: string, caller: Caller, traceparent?: string): Promise<CatalogEvent> {
    const session = this.client.startSession();
    try {
      let published: CatalogEvent | undefined;
      // withTransaction retries the callback on transient errors such as a
      // write conflict with a concurrent publish; the retry then sees the
      // event already published and throws ConflictError.
      await session.withTransaction(async () => {
        const doc = await this.events.findOne({ _id: id }, { session });
        if (!doc) throw new NotFoundError(`event ${id} not found`);
        if (!owns(doc, caller)) throw new ForbiddenError(NOT_OWNER);
        if (doc.status !== 'draft') throw new ConflictError(`event is ${doc.status}, not draft`);
        const read = fromDoc(doc);
        const missing = missingParts(read);
        if (missing.length) throw new IncompleteError(missing);

        const now = new Date();
        const updated = await this.events.findOneAndUpdate(
          { _id: id, status: 'draft', ...atVersion(read.version) },
          { $set: { status: 'published', version: read.version + 1, updatedAt: now } },
          { session, returnDocument: 'after' },
        );
        // A patch landed between the read and this write: the caller publishes what it saw, or not at all.
        if (!updated) throw new ConflictError('event changed while publishing; read it again');
        const ev = fromDoc(updated);
        const envelope = buildPublishedEnvelope(ev, now, updated.businessId);
        await this.outbox.insertOne(newOutboxDoc(EVENT_PUBLISHED_SUBJECT, envelope.id, envelope, traceparent, now), { session });
        published = ev;
      });
      if (!published) throw new Error('publish transaction committed without a result');
      return published;
    } finally {
      await session.endSession();
    }
  }
}

/** In-memory implementation with the same semantics, for unit tests. */
export class MemoryEventsRepo implements EventsRepo {
  private readonly byId = new Map<string, StoredEvent>();
  /** Messages "written to the outbox", for assertions. */
  readonly outbox: Array<{ subject: string; payload: unknown; traceparent?: string | undefined }> = [];

  async create(input: EventCreate, caller: Caller): Promise<CatalogEvent> {
    if ([...this.byId.values()].some((e) => e.slug === input.slug)) {
      throw new ConflictError(`slug "${input.slug}" already exists`);
    }
    const ev = build(input, caller, new Date());
    this.byId.set(ev.id, ev);
    return shown(ev);
  }

  async get(id: string): Promise<CatalogEvent | null> {
    const ev = this.byId.get(id);
    return ev ? shown(ev) : null;
  }

  async getBySlug(slug: string): Promise<CatalogEvent | null> {
    const ev = [...this.byId.values()].find((e) => e.slug === slug);
    return ev ? shown(ev) : null;
  }

  async list(q: ListQuery, now = new Date()): Promise<Page> {
    if (q.status && q.status !== 'published') return EMPTY;
    const after = q.cursor ? decodeCursor(q.cursor) : null;
    const from = listFrom(q, now).toISOString();
    const key = q.city ? cityKey(q.city) : undefined;
    const sorted = [...this.byId.values()]
      .filter((e) => e.status === 'published')
      .filter((e) => e.startsAt >= from && (!key || e.cityKey === key))
      .sort((a, b) => a.startsAt.localeCompare(b.startsAt) || a.id.localeCompare(b.id))
      .filter((e) => !after || e.startsAt > after.s || (e.startsAt === after.s && e.id > after.i));
    const items = sorted.slice(0, q.limit).map(shown);
    const last = items.at(-1);
    return { items, nextCursor: sorted.length > q.limit && last ? encodeCursor(last) : null };
  }

  async cities(now = new Date()): Promise<{ items: City[] }> {
    const from = windowStart(now).toISOString();
    const cities = new Map<string, City & { pins: Coordinates[] }>();
    const upcoming = [...this.byId.values()]
      .filter((e) => e.status === 'published' && e.startsAt >= from && e.cityKey && e.venue)
      .sort((a, b) => a.startsAt.localeCompare(b.startsAt) || a.id.localeCompare(b.id));
    for (const e of upcoming) {
      const city = cities.get(e.cityKey!) ?? { key: e.cityKey!, name: e.venue!.city, events: 0, pins: [] };
      city.events += 1;
      if (e.venue!.coordinates) city.pins.push(e.venue!.coordinates);
      cities.set(e.cityKey!, city);
    }
    return {
      items: [...cities.values()]
        .sort((a, b) => b.events - a.events || a.key.localeCompare(b.key))
        .map(({ pins, ...city }) => withCenter(city, pins)),
    };
  }

  async near(q: NearQuery, now = new Date()): Promise<NearPage> {
    const from = windowStart(now).toISOString();
    const point = { lat: q.lat, lng: q.lng };
    const nearest: NearEvent[] = [...this.byId.values()]
      .filter((e) => e.status === 'published' && e.startsAt >= from && e.venue?.coordinates)
      .map((e) => ({ ...shown(e), distanceMetres: metresBetween(point, e.venue!.coordinates!) }))
      .filter((e) => e.distanceMetres <= q.radiusKm * 1000)
      .sort((a, b) => a.distanceMetres - b.distanceMetres || a.startsAt.localeCompare(b.startsAt) || a.id.localeCompare(b.id))
      .slice(0, NEAR.results);
    return nearPage(nearest, q.offset);
  }

  async listByBusiness(businessId: string, q: BusinessListQuery): Promise<Page> {
    const after = q.cursor ? decodeCreatedCursor(q.cursor) : null;
    const sorted = [...this.byId.values()]
      .filter((e) => e.businessId === businessId)
      .sort((a, b) => b.createdAt.localeCompare(a.createdAt) || b.id.localeCompare(a.id))
      .filter((e) => !after || e.createdAt < after.c || (e.createdAt === after.c && e.id < after.i));
    const items = sorted.slice(0, q.limit).map(shown);
    const last = items.at(-1);
    return { items, nextCursor: sorted.length > q.limit && last ? encodeCreatedCursor(last) : null };
  }

  async adminList(q: AdminListQuery): Promise<{ items: AdminEvent[]; nextCursor: string | null }> {
    const after = q.cursor ? decodeCursor(q.cursor) : null;
    const name = q.q ? new RegExp(nameSearch(q.q), 'i') : null;
    const sorted = [...this.byId.values()]
      .filter((e): e is StoredEvent & { businessId: string } => !!e.businessId)
      .filter((e) => (!q.business || e.businessId === q.business) && (!q.status || e.status === q.status))
      .filter((e) => !name || name.test(e.name))
      .sort((a, b) => b.startsAt.localeCompare(a.startsAt) || b.id.localeCompare(a.id))
      .filter((e) => !after || e.startsAt < after.s || (e.startsAt === after.s && e.id < after.i));
    const items = sorted.slice(0, q.limit).map((e) => ({ ...shown(e), businessId: e.businessId }));
    const last = items.at(-1);
    return { items, nextCursor: sorted.length > q.limit && last ? encodeCursor(last) : null };
  }

  async adminGet(id: string): Promise<AdminEvent | null> {
    const ev = this.byId.get(id);
    return ev?.businessId ? { ...shown(ev), businessId: ev.businessId } : null;
  }

  /** The audit log, oldest first as written; for assertions too. */
  readonly audit: AuditEntry[] = [];

  async unpublish(id: string, actor: Actor, reason: string, traceparent?: string, now = new Date()): Promise<AdminEvent> {
    const ev = this.byId.get(id);
    if (!ev?.businessId) throw NOT_FOUND(id);
    if (ev.status !== 'published') throw NOT_PUBLISHED(ev.status);
    return this.adminAct({ ...ev, businessId: ev.businessId }, UNPUBLISH, actor, reason, traceparent, now);
  }

  async cancel(id: string, actor: Actor, reason: string, traceparent?: string, now = new Date()): Promise<AdminEvent> {
    const ev = this.byId.get(id);
    if (!ev?.businessId) throw NOT_FOUND(id);
    if (ev.status === 'cancelled') return { ...shown(ev), businessId: ev.businessId };
    if (ev.status === 'draft' && !this.audit.some((a) => a.target.id === id && a.action === 'event.unpublished')) throw NOT_CANCELLABLE();
    return this.adminAct({ ...ev, businessId: ev.businessId }, cancelFor(reason), actor, reason, traceparent, now);
  }

  private adminAct(ev: StoredEvent & { businessId: string }, change: AdminChange, actor: Actor, reason: string, traceparent: string | undefined, now: Date): AdminEvent {
    const at = now.toISOString();
    const { status, cancellation } = change.set;
    const stored: StoredEvent = { ...ev, status, version: ev.version + 1, updatedAt: at, ...(cancellation ? { cancellation: { at, ...cancellation } } : {}) };
    this.byId.set(ev.id, stored);
    const result = { ...shown(stored), businessId: ev.businessId };
    this.audit.push({
      id: randomUUID(),
      at,
      actor,
      action: change.action,
      target: { kind: 'event', id: ev.id, name: result.name, businessId: ev.businessId },
      reason,
    });
    this.outbox.push({ subject: change.subject, payload: change.envelope(result, now), traceparent });
    return result;
  }

  async auditList(q: AuditQuery): Promise<{ items: AuditEntry[]; nextCursor: string | null }> {
    const after = q.cursor ? decodeCreatedCursor(q.cursor) : null;
    const sorted = this.audit
      .filter((e) => (!q.event || e.target.id === q.event) && (!q.business || e.target.businessId === q.business))
      .sort((a, b) => b.at.localeCompare(a.at) || b.id.localeCompare(a.id))
      .filter((e) => !after || e.at < after.c || (e.at === after.c && e.id < after.i));
    const items = sorted.slice(0, q.limit);
    const last = items.at(-1);
    return { items, nextCursor: sorted.length > q.limit && last ? auditCursor(last) : null };
  }

  async getMine(id: string, caller: Caller): Promise<CatalogEvent | null> {
    const ev = this.byId.get(id);
    return ev && owns(ev, caller) ? shown(ev) : null;
  }

  async patch(id: string, patch: EventPatch, caller: Caller): Promise<CatalogEvent> {
    const ev = this.byId.get(id);
    if (!ev || !owns(ev, caller)) throw NOT_FOUND(id);
    if (!patchAllowed(ev.status, patch)) throw NOT_DRAFT(ev.status);
    if (ev.version !== patch.version) throw STALE(ev.version, patch.version);
    const { location: _l, ...next } = patched(ev, patch, new Date());
    const stored: StoredEvent = patch.venue ? { ...next, ...derivedOf(patch.venue) } : { ...next, ...(ev.location ? { location: ev.location } : {}) };
    this.byId.set(id, stored);
    return shown(stored);
  }

  async publish(id: string, caller: Caller, traceparent?: string): Promise<CatalogEvent> {
    const ev = this.byId.get(id);
    if (!ev) throw new NotFoundError(`event ${id} not found`);
    if (!owns(ev, caller)) throw new ForbiddenError(NOT_OWNER);
    if (ev.status !== 'draft') throw new ConflictError(`event is ${ev.status}, not draft`);
    const missing = missingParts(ev);
    if (missing.length) throw new IncompleteError(missing);
    const now = new Date();
    const stored: StoredEvent = { ...ev, status: 'published', version: ev.version + 1, updatedAt: now.toISOString() };
    this.byId.set(id, stored);
    const published = shown(stored);
    this.outbox.push({ subject: EVENT_PUBLISHED_SUBJECT, payload: buildPublishedEnvelope(published, now, stored.businessId), traceparent });
    return published;
  }
}
