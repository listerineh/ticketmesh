import { randomUUID } from 'node:crypto';
import { MongoServerError, type Collection, type Db, type Filter } from 'mongodb';
import {
  type CatalogEvent,
  type EventCreate,
  type ListQuery,
  ConflictError,
  InvalidCursorError,
  capacityOf,
} from './domain.js';

export interface Page {
  items: CatalogEvent[];
  nextCursor: string | null;
}

export interface EventsRepo {
  create(input: EventCreate, createdBy: string): Promise<CatalogEvent>;
  get(id: string): Promise<CatalogEvent | null>;
  list(q: ListQuery): Promise<Page>;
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

function build(input: EventCreate, createdBy: string, now: Date): CatalogEvent {
  return {
    ...input,
    // Normalise to UTC so the same instant always sorts the same way.
    startsAt: new Date(input.startsAt).toISOString(),
    id: randomUUID(),
    status: 'draft',
    capacity: capacityOf(input.seatMap),
    createdBy,
    createdAt: now.toISOString(),
    updatedAt: now.toISOString(),
  };
}

interface EventDoc extends Omit<CatalogEvent, 'id' | 'startsAt' | 'createdAt' | 'updatedAt'> {
  _id: string;
  startsAt: Date;
  createdAt: Date;
  updatedAt: Date;
}

function fromDoc({ _id, startsAt, createdAt, updatedAt, ...rest }: EventDoc): CatalogEvent {
  return { ...rest, id: _id, startsAt: startsAt.toISOString(), createdAt: createdAt.toISOString(), updatedAt: updatedAt.toISOString() };
}

export class MongoEventsRepo implements EventsRepo {
  private readonly events: Collection<EventDoc>;

  constructor(private readonly db: Db) {
    this.events = db.collection<EventDoc>('events');
  }

  async ensureIndexes(): Promise<void> {
    await this.events.createIndexes([
      { key: { slug: 1 }, name: 'slug_unique', unique: true },
      { key: { status: 1, startsAt: 1, _id: 1 }, name: 'status_startsAt' },
      { key: { startsAt: 1, _id: 1 }, name: 'startsAt' },
    ]);
  }

  async ping(): Promise<void> {
    await this.db.command({ ping: 1 });
  }

  async create(input: EventCreate, createdBy: string): Promise<CatalogEvent> {
    const ev = build(input, createdBy, new Date());
    const { id, startsAt, createdAt, updatedAt, ...rest } = ev;
    try {
      await this.events.insertOne({ ...rest, _id: id, startsAt: new Date(startsAt), createdAt: new Date(createdAt), updatedAt: new Date(updatedAt) });
    } catch (err) {
      if (err instanceof MongoServerError && err.code === 11000) {
        throw new ConflictError(`slug "${input.slug}" already exists`);
      }
      throw err;
    }
    return ev;
  }

  async get(id: string): Promise<CatalogEvent | null> {
    const doc = await this.events.findOne({ _id: id });
    return doc ? fromDoc(doc) : null;
  }

  async list(q: ListQuery): Promise<Page> {
    const filter: Filter<EventDoc> = {};
    if (q.status) filter.status = q.status;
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
}

/** In-memory implementation with the same semantics, for unit tests. */
export class MemoryEventsRepo implements EventsRepo {
  private readonly byId = new Map<string, CatalogEvent>();

  async create(input: EventCreate, createdBy: string): Promise<CatalogEvent> {
    if ([...this.byId.values()].some((e) => e.slug === input.slug)) {
      throw new ConflictError(`slug "${input.slug}" already exists`);
    }
    const ev = build(input, createdBy, new Date());
    this.byId.set(ev.id, ev);
    return ev;
  }

  async get(id: string): Promise<CatalogEvent | null> {
    return this.byId.get(id) ?? null;
  }

  async list(q: ListQuery): Promise<Page> {
    const after = q.cursor ? decodeCursor(q.cursor) : null;
    const sorted = [...this.byId.values()]
      .filter((e) => !q.status || e.status === q.status)
      .sort((a, b) => a.startsAt.localeCompare(b.startsAt) || a.id.localeCompare(b.id))
      .filter((e) => !after || e.startsAt > after.s || (e.startsAt === after.s && e.id > after.i));
    const items = sorted.slice(0, q.limit);
    const last = items.at(-1);
    return { items, nextCursor: sorted.length > q.limit && last ? encodeCursor(last) : null };
  }
}
