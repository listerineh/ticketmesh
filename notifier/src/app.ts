import { randomUUID } from 'node:crypto';
import websocket from '@fastify/websocket';
import Fastify, { type FastifyInstance, type FastifyReply, type FastifyRequest, type FastifyServerOptions } from 'fastify';
import { z } from 'zod';
import type { Hub } from './hub.js';
import type { NotificationStore } from './store.js';

export interface AppDeps {
  store: NotificationStore;
  hub: Hub;
  /** Resolves when every dependency answers; rejects otherwise. */
  ping: () => Promise<void>;
  ticketTtlMs: number;
  logger?: FastifyServerOptions['logger'];
  /** WebSocket ping interval; proxies drop silent connections. */
  heartbeatMs?: number;
}

export interface App {
  app: FastifyInstance;
  /** Flip readiness to failing before shutdown so traffic drains first. */
  startDraining: () => void;
}

const validID = /^[A-Za-z0-9._-]{8,128}$/;
const TICKET = /^[A-Za-z0-9_-]{43}$/; // 32 random bytes, base64url

function sendError(reply: FastifyReply, req: FastifyRequest, status: number, code: string, message: string) {
  return reply.status(status).send({ error: { code, message, request_id: req.id } });
}

/** Identity set by the sidecar after it verified the token. */
function caller(req: FastifyRequest): string | null {
  const h = req.headers['x-user-id'];
  return typeof h === 'string' && h.length > 0 ? h : null;
}

/** Never log the query string: on /ws it carries the ticket. */
export const loggerSerializers = {
  req: (req: FastifyRequest) => ({ id: req.id, method: req.method, url: req.url.split('?')[0] ?? '' }),
};

const ListQuery = z.object({ limit: z.coerce.number().int().min(1).max(100).default(50) });

declare module 'fastify' {
  interface FastifyRequest {
    wsBuyer?: string;
  }
}

export function buildApp(deps: AppDeps): App {
  let draining = false;
  const app = Fastify({
    logger: deps.logger ?? false,
    bodyLimit: 1024,
    requestIdHeader: false, // validated below
    genReqId: (req) => {
      const h = req.headers['x-request-id'];
      return typeof h === 'string' && validID.test(h) ? h : randomUUID().replaceAll('-', '');
    },
  });

  app.addHook('onRequest', async (req, reply) => {
    reply.header('x-request-id', req.id);
  });
  app.setNotFoundHandler((req, reply) => sendError(reply, req, 404, 'route_not_found', `no route for ${req.url.split('?')[0]}`));
  app.setErrorHandler((err, req, reply) => {
    if (err instanceof z.ZodError) return sendError(reply, req, 400, 'validation_failed', 'request is invalid');
    // Fastify's own 4xx (body too large, malformed JSON, bad content type).
    const status = (err as { statusCode?: unknown }).statusCode;
    if (typeof status === 'number' && status >= 400 && status < 500) {
      return sendError(reply, req, status, (err as { code?: string }).code?.toLowerCase() ?? 'bad_request', (err as Error).message);
    }
    req.log.error({ err }, 'unhandled error');
    return sendError(reply, req, 500, 'internal', 'internal error');
  });

  app.register(websocket, { options: { maxPayload: 1024 } }); // clients only send pongs
  app.register(async (r) => {
    // Step 1 of the WebSocket handshake: an authenticated POST (the sidecar
    // checked the token) trades identity for a single-use, short-lived ticket.
    r.post('/v1/notifications/ws-ticket', async (req, reply) => {
      const buyer = caller(req);
      if (!buyer) return sendError(reply, req, 401, 'unauthorized', 'missing caller identity');
      const ticket = await deps.store.issueTicket(buyer, deps.ticketTtlMs);
      return reply.status(201).header('cache-control', 'no-store').send({ ticket, expiresInMs: deps.ticketTtlMs });
    });

    r.get('/v1/notifications', async (req, reply) => {
      const buyer = caller(req);
      if (!buyer) return sendError(reply, req, 401, 'unauthorized', 'missing caller identity');
      const { limit } = ListQuery.parse(req.query);
      return { items: await deps.store.list(buyer, limit) };
    });

    // Step 2: the browser connects with ?ticket=. Browsers cannot set an
    // Authorization header on the upgrade, so the sidecar lets this route
    // through and the ticket is the credential. It is checked BEFORE the
    // upgrade (preValidation), so a bad ticket gets a plain 401.
    r.get(
      '/v1/notifications/ws',
      {
        websocket: true,
        preValidation: async (req, reply) => {
          const t = (req.query as { ticket?: unknown }).ticket;
          const buyer = typeof t === 'string' && TICKET.test(t) ? await deps.store.redeemTicket(t) : null;
          if (!buyer) return sendError(reply, req, 401, 'invalid_ticket', 'missing, expired or already used ticket');
          req.wsBuyer = buyer;
        },
      },
      (socket, req) => {
        const buyer = req.wsBuyer;
        if (!buyer || draining) {
          socket.close(1013, 'try again later');
          return;
        }
        if (!deps.hub.add(buyer, socket)) {
          socket.close(1008, 'too many connections');
          return;
        }
        socket.send(JSON.stringify({ type: 'ready' }));
        const beat = setInterval(() => socket.ping(), deps.heartbeatMs ?? 25_000);
        socket.on('close', () => {
          clearInterval(beat);
          deps.hub.remove(buyer, socket);
        });
      },
    );
  });

  app.get('/healthz', async () => ({ status: 'ok' }));
  app.get('/readyz', async (_req, reply) => {
    if (draining) return reply.status(503).send({ status: 'draining' });
    try {
      await deps.ping();
      return { status: 'ok', connections: deps.hub.connections };
    } catch {
      return reply.status(503).send({ status: 'unavailable' });
    }
  });

  return {
    app,
    startDraining: () => {
      draining = true;
    },
  };
}
