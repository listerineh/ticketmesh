// k6 load test for the buyer's order list (slice e, C6): GET /v1/orders, the first page of My
// tickets. One buyer with 25 orders (more than a page of 20), so each read walks the index for
// 21 rows and answers with a cursor.
//
//   read  100 requests/s for 60 s through gateway → sidecar → orders → Postgres. Records the
//         first page's p95 in docs/verified-facts.md; gates only on failures and the page shape.
//
// Run with `make load-orders` (rate limits off via load/compose.load.yml).
import http from 'k6/http';
import { check, fail, sleep } from 'k6';

const BASE = __ENV.BASE_URL || 'http://gateway:8080';
const ORDERS = 25;

export const options = {
  setupTimeout: '2m',
  summaryTrendStats: ['min', 'med', 'avg', 'p(90)', 'p(95)', 'p(99)', 'max'],
  scenarios: {
    read: {
      executor: 'constant-arrival-rate', exec: 'read',
      rate: 100, timeUnit: '1s', duration: '60s', preAllocatedVUs: 50, maxVUs: 200,
    },
  },
  thresholds: {
    // A threshold over no samples passes: require the reads to have happened (100/s x 60 s).
    'http_reqs{name:my_orders}': ['count>5500'],
    'http_req_failed{name:my_orders}': ['rate<0.001'],
    checks: ['rate>0.999'],
  },
};

const json = { 'Content-Type': 'application/json' };

function must(res, status, what) {
  if (res.status !== status) fail(`${what}: ${res.status} ${res.body}`);
  return res;
}

function token(email, password) {
  return must(http.post(`${BASE}/v1/auth/token`, JSON.stringify({ email, password }), { headers: json }),
    200, `login ${email}`).json('access_token');
}

export function setup() {
  const org = token(__ENV.ORGANIZER_EMAIL || 'organizer@ticketmesh.test',
    __ENV.ORGANIZER_PASSWORD || 'local-organizer-pass');
  const auth = { ...json, Authorization: `Bearer ${org}` };
  const ev = must(http.post(`${BASE}/v1/events`, JSON.stringify({
    slug: `load-orders-${Date.now()}`,
    name: 'Load test: my orders',
    venue: { name: 'Load hall', city: 'Quito' },
    startsAt: '2030-01-01T20:00:00-05:00',
    currency: 'USD',
    seatMap: { blocks: [
      { kind: 'seated', id: 'sala', name: 'Sala', priceCents: 4000, rows: [{ label: 'A', seats: ORDERS }] },
    ] },
    limits: { maxPerOrder: 10 },
  }), { headers: auth }), 201, 'create event').json('id');
  // No Content-Type without a body: Fastify rejects an empty JSON body.
  must(http.post(`${BASE}/v1/events/${ev}/publish`, null, { headers: { Authorization: auth.Authorization } }),
    200, 'publish');

  const buyer = { email: `load-orders-${Date.now()}@ticketmesh.test`, password: 'a-long-buyer-password' };
  must(http.post(`${BASE}/v1/auth/register`, JSON.stringify(buyer), { headers: json }), 201, 'register');
  const me = { ...json, Authorization: `Bearer ${token(buyer.email, buyer.password)}` };

  // Inventory materialises the event asynchronously: the first order retries until it is there.
  for (let i = 1; i <= ORDERS; i++) {
    let res;
    for (let tries = 0; tries < 60; tries++) {
      res = http.post(`${BASE}/v1/orders`,
        JSON.stringify({ eventId: ev, seatIds: [`sala-A-${i}`], paymentToken: 'tok_ok' }),
        { headers: { ...me, 'Idempotency-Key': `load-orders-${ev}-${i}` },
          responseCallback: http.expectedStatuses(200, 201, 404) });
      if (res.status !== 404) break;
      sleep(0.5);
    }
    must(res, 201, `order ${i}`);
  }
  return { auth: me.Authorization };
}

export function read({ auth }) {
  const res = http.get(`${BASE}/v1/orders`, { headers: { Authorization: auth }, tags: { name: 'my_orders' } });
  check(res, {
    'a page of 20 and a cursor': (r) => {
      if (r.status !== 200) return false;
      const body = r.json();
      return body.items.length === 20 && typeof body.nextCursor === 'string';
    },
  });
}
