import { createHash, randomUUID } from 'node:crypto';
import Fastify, { type FastifyInstance, type FastifyReply, type FastifyRequest, type FastifyServerOptions } from 'fastify';
import { context, propagation } from '@opentelemetry/api';
import { ZodError } from 'zod';
import {
  type Actor,
  type AdminEvent,
  AdminListQuery,
  AuditQuery,
  BusinessListQuery,
  CancelInput,
  type Caller,
  ConflictError,
  EventCreate,
  EventPatch,
  NearQuery,
  ForbiddenError,
  IncompleteError,
  InvalidCursorError,
  ListQuery,
  NotCancellableError,
  NotDraftError,
  NotFoundError,
  NotPublishedError,
  UnpublishInput,
  VersionConflictError,
} from './domain.js';
import { registerTick } from './pubsub.js';
import type { EventsRepo } from './repo.js';
import { VenueCreate, VenueListQuery, VenueUpdate, type VenuesRepo } from './venues.js';

export interface AppDeps {
  repo: EventsRepo;
  /** The venue library (C10). Without it, its routes do not exist (tests about events only). */
  venues?: VenuesRepo;
  /** Resolves when every dependency answers; rejects otherwise. */
  ping: () => Promise<void>;
  logger?: FastifyServerOptions['logger'];
  bodyLimit?: number;
  /** Called after a publish commits: wakes the relay (NATS), or publishes
   * the outbox before answering (Pub/Sub on Cloud Run, nothing runs after). */
  onPublished?: () => void | Promise<unknown>;
  /** Pub/Sub mode: periodic work for POST /internal/tick. */
  tick?: () => Promise<Record<string, number>>;
}

export interface App {
  app: FastifyInstance;
  /** Flip readiness to failing before shutdown so traffic drains first. */
  startDraining: () => void;
}

const validID = /^[A-Za-z0-9._-]{8,128}$/;

declare module 'fastify' {
  interface FastifyContextConfig {
    /** A public read (C12–C14, the public event): cacheable at the edge, with an ETag (B14). */
    publicRead?: boolean;
  }
}

/**
 * B14 (TicketStudio F4 slice c, decision 7): shared caches keep a public read for 60 s and may
 * serve it up to 5 minutes stale while they revalidate; browsers always revalidate (max-age=0).
 */
export const PUBLIC_READ_CACHE = 'public, max-age=0, s-maxage=60, stale-while-revalidate=300';
const publicRead = { config: { publicRead: true } };

/** A strong ETag of the body: the same bytes, the same tag. */
export const etagOf = (body: string | Buffer): string => `"${createHash('sha256').update(body).digest('base64url').slice(0, 27)}"`;

/** `If-None-Match` holds the tag (weakly compared, as RFC 9110 says for GET), or `*`. */
function matches(ifNoneMatch: string | undefined, etag: string): boolean {
  if (!ifNoneMatch) return false;
  return ifNoneMatch.split(',').some((t) => {
    const tag = t.trim();
    return tag === '*' || tag.replace(/^W\//, '') === etag;
  });
}

function sendError(reply: FastifyReply, req: FastifyRequest, status: number, code: string, message: string, details?: unknown) {
  return reply.status(status).send({ error: { code, message, request_id: req.id, ...(details ? { details } : {}) } });
}

export function buildApp(deps: AppDeps): App {
  let draining = false;
  const app = Fastify({
    logger: deps.logger ?? false,
    bodyLimit: deps.bodyLimit ?? 256 * 1024,
    requestIdHeader: false, // we validate it ourselves below
    genReqId: (req) => {
      const h = req.headers['x-request-id'];
      return typeof h === 'string' && validID.test(h) ? h : randomUUID().replaceAll('-', '');
    },
  });

  app.addHook('onRequest', async (req, reply) => {
    reply.header('x-request-id', req.id);
  });

  // B14: a 200 on a public read gets the edge cache's headers and an ETag; a request that already
  // holds that tag gets 304 with no body. Errors and every other route are left as they are.
  app.addHook('onSend', async (req, reply, payload) => {
    if (!req.routeOptions.config.publicRead || reply.statusCode !== 200) return payload;
    if (typeof payload !== 'string' && !Buffer.isBuffer(payload)) return payload;
    const etag = etagOf(payload);
    reply.header('cache-control', PUBLIC_READ_CACHE).header('etag', etag);
    if (!matches(req.headers['if-none-match'], etag)) return payload;
    reply.code(304).removeHeader('content-type').removeHeader('content-length');
    return '';
  });

  app.setNotFoundHandler((req, reply) => sendError(reply, req, 404, 'route_not_found', `no route for ${req.url}`));

  app.setErrorHandler((err, req, reply) => {
    if (err instanceof ZodError) {
      return sendError(reply, req, 400, 'validation_failed', 'request is invalid', err.issues.map((i) => ({ path: i.path.join('.'), message: i.message })));
    }
    if (err instanceof ConflictError) return sendError(reply, req, 409, 'conflict', err.message);
    if (err instanceof VersionConflictError) return sendError(reply, req, 409, 'version_conflict', err.message);
    if (err instanceof NotDraftError) return sendError(reply, req, 409, 'event_not_draft', err.message);
    if (err instanceof NotPublishedError) return sendError(reply, req, 409, 'event_not_published', err.message);
    if (err instanceof NotCancellableError) return sendError(reply, req, 409, 'event_not_cancellable', err.message);
    if (err instanceof IncompleteError) return sendError(reply, req, 422, 'event_incomplete', err.message, { missing: err.missing });
    if (err instanceof NotFoundError) return sendError(reply, req, 404, 'not_found', err.message);
    if (err instanceof ForbiddenError) return sendError(reply, req, 403, 'forbidden', err.message);
    if (err instanceof InvalidCursorError) return sendError(reply, req, 400, 'invalid_cursor', err.message);
    const status = typeof (err as { statusCode?: unknown }).statusCode === 'number' ? (err as { statusCode: number }).statusCode : 500;
    if (status >= 500) {
      req.log.error({ err }, 'unhandled error');
      return sendError(reply, req, 500, 'internal', 'internal error');
    }
    // Fastify's own 4xx (malformed JSON, body too large, bad content type).
    return sendError(reply, req, status, (err as { code?: string }).code?.toLowerCase() ?? 'bad_request', (err as Error).message);
  });

  app.get('/healthz', async () => ({ status: 'ok' }));

  app.get('/readyz', async (req, reply) => {
    if (draining) return reply.status(503).send({ status: 'draining' });
    try {
      await Promise.race([deps.ping(), new Promise((_, rej) => setTimeout(() => rej(new Error('ping timeout')), 1000))]);
      return { status: 'ok' };
    } catch (err) {
      req.log.warn({ err }, 'not ready');
      return reply.status(503).send({ status: 'unavailable' });
    }
  });

  app.post('/v1/events', async (req, reply) => {
    const caller = callerOf(req);
    if (!caller) return sendError(reply, req, 401, 'unauthorized', 'missing caller identity');
    // Events belong to a business (ADR 0010); the sidecar lets only members through.
    if (!caller.businessId) return sendError(reply, req, 403, 'forbidden', 'events are created by a business member');
    const input = EventCreate.parse(req.body);
    const ev = await deps.repo.create(input, caller);
    return reply.status(201).header('location', `/v1/events/${ev.id}`).send(ev);
  });

  app.post<{ Params: { id: string } }>('/v1/events/:id/publish', async (req, reply) => {
    const caller = callerOf(req);
    if (!caller) return sendError(reply, req, 401, 'unauthorized', 'missing caller identity');
    // Capture this request's trace context so the event, published later by
    // the relay, continues the same trace on the consumer side.
    const carrier: Record<string, string> = {};
    propagation.inject(context.active(), carrier);
    const ev = await deps.repo.publish(req.params.id, caller, carrier.traceparent);
    try {
      await deps.onPublished?.();
    } catch (err) {
      // The publish is committed; the outbox row waits for the next tick.
      req.log.error({ err }, 'outbox drain after publish failed');
    }
    return ev;
  });

  // C11, slice d: a draft of the caller's business changes at the version it was read at.
  // Another business's event is 404, as if it were not there.
  app.patch<{ Params: { id: string } }>('/v1/events/:id', async (req, reply) => {
    const caller = callerOf(req);
    if (!caller) return sendError(reply, req, 401, 'unauthorized', 'missing caller identity');
    if (!caller.businessId) return sendError(reply, req, 403, 'forbidden', 'events are changed by a business member');
    return deps.repo.patch(req.params.id, EventPatch.parse(req.body), caller);
  });

  app.get('/v1/events', publicRead, async (req) => deps.repo.list(ListQuery.parse(req.query)));
  // C13: the cities with upcoming published events. Public, like the list; a static route, so
  // Fastify matches it before `/v1/events/:id`.
  app.get('/v1/events/cities', publicRead, async () => deps.repo.cities());
  // C14: published events with a pin near a point, nearest first. Public and static too.
  app.get('/v1/events/near', publicRead, async (req) => deps.repo.near(NearQuery.parse(req.query)));

  // C11: the caller's business's events, drafts included, newest first. The sidecar lets only
  // role business through; the business itself comes from X-Business-Id.
  app.get('/v1/business/events', async (req, reply) => {
    const caller = callerOf(req);
    if (!caller) return sendError(reply, req, 401, 'unauthorized', 'missing caller identity');
    if (!caller.businessId) return sendError(reply, req, 403, 'forbidden', 'only a business member lists its events');
    return deps.repo.listByBusiness(caller.businessId, BusinessListQuery.parse(req.query));
  });

  app.get<{ Params: { id: string } }>('/v1/business/events/:id', async (req, reply) => {
    const caller = callerOf(req);
    if (!caller) return sendError(reply, req, 401, 'unauthorized', 'missing caller identity');
    if (!caller.businessId) return sendError(reply, req, 403, 'forbidden', 'only a business member reads its events');
    const ev = await deps.repo.getMine(req.params.id, caller);
    return ev ?? sendError(reply, req, 404, 'not_found', `event ${req.params.id} not found`);
  });

  // C21 (F6 slice b): every event for admins. The sidecar lets only role admin through
  // (`GET /v1/admin=role:admin`); the role header is checked again here, as defense in depth.
  app.get('/v1/admin/events', async (req, reply) => {
    if (!adminCaller(req, reply)) return reply;
    return deps.repo.adminList(AdminListQuery.parse(req.query));
  });

  app.get<{ Params: { id: string } }>('/v1/admin/events/:id', async (req, reply) => {
    if (!adminCaller(req, reply)) return reply;
    const ev = await deps.repo.adminGet(req.params.id);
    return ev ?? sendError(reply, req, 404, 'not_found', `event ${req.params.id} not found`);
  });

  // C22 and C23: what an admin does to an event, with a reason (`POST /v1/admin=role:admin` at the
  // sidecar). The audit row names the admin by the token's `sub` and `email` (X-User-Id,
  // X-User-Email).
  const adminAction = async (
    req: FastifyRequest<{ Params: { id: string } }>,
    reply: FastifyReply,
    parse: (body: unknown) => { reason: string },
    act: (id: string, actor: Actor, reason: string, traceparent?: string) => Promise<AdminEvent>,
  ) => {
    const caller = adminCaller(req, reply);
    if (!caller) return reply;
    const email = req.headers['x-user-email'];
    if (typeof email !== 'string' || email === '') {
      return sendError(reply, req, 403, 'insufficient_role', 'the audit log names the admin by email; the token has none');
    }
    const { reason } = parse(req.body ?? {});
    const carrier: Record<string, string> = {};
    propagation.inject(context.active(), carrier);
    const ev = await act(req.params.id, { id: caller.userId, email }, reason, carrier.traceparent);
    try {
      await deps.onPublished?.();
    } catch (err) {
      // The change is committed; the outbox row waits for the next tick.
      req.log.error({ err }, 'outbox drain after an admin action failed');
    }
    return ev;
  };

  // C22: takes a published event off sale; it is a draft again.
  app.post<{ Params: { id: string } }>('/v1/admin/events/:id/unpublish', (req, reply) =>
    adminAction(req, reply, (body) => UnpublishInput.parse(body), (...args) => deps.repo.unpublish(...args)),
  );

  // C23: cancels an event for good; a second call answers the same event.
  app.post<{ Params: { id: string } }>('/v1/admin/events/:id/cancel', (req, reply) =>
    adminAction(req, reply, (body) => CancelInput.parse(body), (...args) => deps.repo.cancel(...args)),
  );

  // C24: the audit log, newest first.
  app.get('/v1/admin/audit', async (req, reply) => {
    if (!adminCaller(req, reply)) return reply;
    return deps.repo.auditList(AuditQuery.parse(req.query));
  });

  // C10: the business's venue library. Same door as C11: role business at the sidecar, the
  // business from X-Business-Id. Another business's venue is 404, never 403.
  const venues = deps.venues;
  if (venues) {
    const businessOf = (req: FastifyRequest, reply: FastifyReply): string | null => {
      const caller = callerOf(req);
      if (!caller) {
        void sendError(reply, req, 401, 'unauthorized', 'missing caller identity');
        return null;
      }
      if (!caller.businessId) {
        void sendError(reply, req, 403, 'forbidden', 'only a business member keeps venues');
        return null;
      }
      return caller.businessId;
    };

    app.get('/v1/business/venues', async (req, reply) => {
      const business = businessOf(req, reply);
      if (!business) return reply;
      return venues.list(business, VenueListQuery.parse(req.query));
    });

    app.post('/v1/business/venues', async (req, reply) => {
      const business = businessOf(req, reply);
      if (!business) return reply;
      const venue = await venues.create(VenueCreate.parse(req.body), business);
      return reply.status(201).header('location', `/v1/business/venues/${venue.id}`).send(venue);
    });

    app.get<{ Params: { id: string } }>('/v1/business/venues/:id', async (req, reply) => {
      const business = businessOf(req, reply);
      if (!business) return reply;
      const venue = await venues.get(req.params.id, business);
      return venue ?? sendError(reply, req, 404, 'not_found', `venue ${req.params.id} not found`);
    });

    app.put<{ Params: { id: string } }>('/v1/business/venues/:id', async (req, reply) => {
      const business = businessOf(req, reply);
      if (!business) return reply;
      return venues.put(req.params.id, VenueUpdate.parse(req.body), business);
    });
  }

  if (deps.tick) registerTick(app, deps.tick);

  // Public event pages use the slug (TicketStudio's /events/{slug}).
  app.get<{ Params: { slug: string } }>('/v1/events/slug/:slug', publicRead, async (req, reply) => {
    const ev = await deps.repo.getBySlug(req.params.slug);
    // Public reads never show a draft (decided 2026-12-09): it is not found until published. A
    // cancelled event is: it says so, and why (C23).
    if (!ev || ev.status === 'draft') return sendError(reply, req, 404, 'not_found', `event ${req.params.slug} not found`);
    return ev;
  });

  app.get<{ Params: { id: string } }>('/v1/events/:id', publicRead, async (req, reply) => {
    const ev = await deps.repo.get(req.params.id);
    if (!ev || ev.status === 'draft') return sendError(reply, req, 404, 'not_found', `event ${req.params.id} not found`);
    return ev;
  });

  return { app, startDraining: () => { draining = true; } };
}

/** An admin caller, or the error already sent: 401 without identity, 403 without the role. */
function adminCaller(req: FastifyRequest, reply: FastifyReply): Caller | null {
  const caller = callerOf(req);
  if (!caller) {
    void sendError(reply, req, 401, 'unauthorized', 'missing caller identity');
    return null;
  }
  const roles = req.headers['x-user-roles'];
  if (typeof roles !== 'string' || !roles.split(',').includes('admin')) {
    void sendError(reply, req, 403, 'insufficient_role', 'admin only');
    return null;
  }
  return caller;
}

/**
 * The caller, from the identity headers only the auth sidecar sets (it drops any a client sends).
 * Refusing writes without them is defense in depth, not the access check.
 */
function callerOf(req: { headers: Record<string, string | string[] | undefined> }): Caller | null {
  const userId = req.headers['x-user-id'];
  if (typeof userId !== 'string' || userId === '') return null;
  const businessId = req.headers['x-business-id'];
  return { userId, businessId: typeof businessId === 'string' && businessId !== '' ? businessId : undefined };
}
