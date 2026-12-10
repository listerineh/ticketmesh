// k6 load test for the seat-map read (phase 12): GET availability, the request every event
// page makes on open and then every 5 s while visible. One event of 2,000 seats (40 rows x 50,
// the size TicketStudio's map budget is measured with) and one standing zone.
//
//   read  200 requests/s for 60 s: a busy on-sale's page views for one event. Budget:
//         p99 < 100 ms, failures < 0.1%. Each answer must carry all 2,000 seats and the zone.
//
// Run with `make load-availability` (rate limits off via load/compose.load.yml).
import http from 'k6/http';
import { check, fail, sleep } from 'k6';

const BASE = __ENV.BASE_URL || 'http://gateway:8080';
const ROWS = 40;
const PER_ROW = 50;

export const options = {
  setupTimeout: '2m',
  summaryTrendStats: ['min', 'med', 'avg', 'p(90)', 'p(95)', 'p(99)', 'max'],
  scenarios: {
    read: {
      executor: 'constant-arrival-rate', exec: 'read',
      rate: 200, timeUnit: '1s', duration: '60s', preAllocatedVUs: 100, maxVUs: 500,
    },
  },
  thresholds: {
    // A threshold over no samples passes: require the reads to have happened (200/s x 60 s).
    'http_reqs{name:availability}': ['count>11000'],
    'http_req_duration{name:availability}': ['p(99)<100'],
    'http_req_failed{name:availability}': ['rate<0.001'],
    checks: ['rate>0.999'],
  },
};

const json = { 'Content-Type': 'application/json' };

function must(res, status, what) {
  if (res.status !== status) fail(`${what}: ${res.status} ${res.body}`);
  return res;
}

export function setup() {
  const org = must(http.post(`${BASE}/v1/auth/token`, JSON.stringify({
    email: __ENV.ORGANIZER_EMAIL || 'organizer@ticketmesh.test',
    password: __ENV.ORGANIZER_PASSWORD || 'local-organizer-pass',
  }), { headers: json }), 200, 'organizer login').json('access_token');
  const auth = { ...json, Authorization: `Bearer ${org}` };

  const rows = [];
  for (let r = 1; r <= ROWS; r++) rows.push({ label: `R${r}`, seats: PER_ROW, gaps: [25] });
  const ev = must(http.post(`${BASE}/v1/events`, JSON.stringify({
    slug: `load-availability-${Date.now()}`,
    name: 'Load test: availability',
    venue: { name: 'Load hall', city: 'Quito' },
    startsAt: '2030-01-01T20:00:00-05:00',
    currency: 'USD',
    seatMap: { blocks: [
      { kind: 'seated', id: 'sala', name: 'Sala', priceCents: 4000, rows },
      { kind: 'standing', id: 'pista', name: 'Pista', priceCents: 1500, capacity: 500 },
    ] },
    limits: { maxPerOrder: 10 },
  }), { headers: auth }), 201, 'create v2 event').json('id');
  // No Content-Type without a body: Fastify rejects an empty JSON body.
  must(http.post(`${BASE}/v1/events/${ev}/publish`, null, { headers: { Authorization: auth.Authorization } }), 200, 'publish');

  // Inventory materialises the published event asynchronously.
  for (let i = 0; i < 60; i++) {
    const res = http.get(`${BASE}/v1/inventory/events/${ev}/availability`, {
      responseCallback: http.expectedStatuses(200, 404),
    });
    if (res.status === 200) return { ev };
    sleep(0.5);
  }
  fail('inventory never materialised the event');
}

export function read({ ev }) {
  const res = http.get(`${BASE}/v1/inventory/events/${ev}/availability`, { tags: { name: 'availability' } });
  check(res, {
    'all 2,000 seats and the zone': (r) => {
      if (r.status !== 200) return false;
      const body = r.json();
      return Object.keys(body.seats).length === ROWS * PER_ROW && body.zones.pista.available === 500;
    },
  });
}
