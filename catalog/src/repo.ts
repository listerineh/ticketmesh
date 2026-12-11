import { randomUUID } from 'node:crypto';
import { MongoServerError, type Collection, type Db, type Filter, type MongoClient } from 'mongodb';
import {
  type CatalogEvent,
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
  NotFoundError,
  capacityOf,
} from './domain.js';
import { EVENT_PUBLISHED_SUBJECT, buildPublishedEnvelope } from './events.js';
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
  /** The public list: drafts never show, and `status=draft` is an empty page. */
  list(q: ListQuery): Promise<Page>;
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
}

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

/** An event as stored: the public shape plus the owning business, which the API does not show. */
type StoredEvent = CatalogEvent & { businessId?: string };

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
    createdAt: now.toISOString(),
    updatedAt: now.toISOString(),
  };
}

/** The public shape: the owning business stays inside catalog. */
function shown({ businessId: _, ...ev }: StoredEvent): CatalogEvent {
  return ev;
}

interface EventDoc extends Omit<StoredEvent, 'id' | 'startsAt' | 'createdAt' | 'updatedAt' | 'version'> {
  _id: string;
  version?: number;
  startsAt: Date;
  createdAt: Date;
  updatedAt: Date;
}

function fromDoc({ _id, startsAt, createdAt, updatedAt, businessId: _, version, ...rest }: EventDoc): CatalogEvent {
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

  constructor(
    private readonly db: Db,
    private readonly client: MongoClient,
  ) {
    this.events = db.collection<EventDoc>('events');
    this.outbox = db.collection<OutboxDoc>('outbox');
  }

  async ensureIndexes(): Promise<void> {
    await this.events.createIndexes([
      { key: { slug: 1 }, name: 'slug_unique', unique: true },
      { key: { status: 1, startsAt: 1, _id: 1 }, name: 'status_startsAt' },
      { key: { startsAt: 1, _id: 1 }, name: 'startsAt' },
      { key: { businessId: 1, createdAt: -1, _id: -1 }, name: 'business_createdAt' },
    ]);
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

  async list(q: ListQuery): Promise<Page> {
    if (q.status === 'draft') return EMPTY;
    const filter: Filter<EventDoc> = { status: q.status ?? { $ne: 'draft' } };
    if (q.cursor) {
      const c = decodeCursor(q.cursor);
      const s = new Date(c.s);
      filter.$or = [{ startsAt: { $gt: s } }, { startsAt: s, _id: { $gt: c.i } }];
    }
    const docs = await this.events.find(filter).sort({ startsAt: 1, _id: 1 }).limit(q.limit + 1).toArray();
    const items = docs.slice(0, q.limit).map(fromDoc);
    const last = items.at(-1);
    return { items, nextCursor: docs.length > q.limit && last ? encodeCursor(last) : null };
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
    const unset = patch.description === null ? { $unset: { description: '' as const } } : {};
    const updated = await this.events.findOneAndUpdate(
      { _id: id, status: doc.status, ...atVersion(patch.version) },
      { $set: { ...rest, startsAt: new Date(startsAt), updatedAt: new Date(updatedAt) }, ...unset },
      { returnDocument: 'after' },
    );
    if (updated) return fromDoc(updated);
    // Another write won between the read and this one: say which.
    const now = await this.events.findOne({ _id: id });
    if (!now) throw NOT_FOUND(id);
    if (!patchAllowed(now.status, patch)) throw NOT_DRAFT(now.status);
    throw STALE(now.version ?? 1, patch.version);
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
        const envelope = buildPublishedEnvelope(ev, now);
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

  async list(q: ListQuery): Promise<Page> {
    if (q.status === 'draft') return EMPTY;
    const after = q.cursor ? decodeCursor(q.cursor) : null;
    const sorted = [...this.byId.values()]
      .filter((e) => e.status !== 'draft' && (!q.status || e.status === q.status))
      .sort((a, b) => a.startsAt.localeCompare(b.startsAt) || a.id.localeCompare(b.id))
      .filter((e) => !after || e.startsAt > after.s || (e.startsAt === after.s && e.id > after.i));
    const items = sorted.slice(0, q.limit).map(shown);
    const last = items.at(-1);
    return { items, nextCursor: sorted.length > q.limit && last ? encodeCursor(last) : null };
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

  async getMine(id: string, caller: Caller): Promise<CatalogEvent | null> {
    const ev = this.byId.get(id);
    return ev && owns(ev, caller) ? shown(ev) : null;
  }

  async patch(id: string, patch: EventPatch, caller: Caller): Promise<CatalogEvent> {
    const ev = this.byId.get(id);
    if (!ev || !owns(ev, caller)) throw NOT_FOUND(id);
    if (!patchAllowed(ev.status, patch)) throw NOT_DRAFT(ev.status);
    if (ev.version !== patch.version) throw STALE(ev.version, patch.version);
    const stored = patched(ev, patch, new Date());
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
    this.outbox.push({ subject: EVENT_PUBLISHED_SUBJECT, payload: buildPublishedEnvelope(published, now), traceparent });
    return published;
  }
}
