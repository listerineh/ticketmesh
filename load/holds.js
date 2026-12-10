// k6 load test for the seat-hold path, the hot path of a flash sale:
// gateway -> inventory sidecar (JWT) -> inventory -> Postgres row locks.
//
// Three scenarios, one after the other:
//   flash  500 buyers race for 100 hot seats, exactly 5 per seat. Correctness
//          under contention: exactly 100 holds, 400 conflicts, never more.
//   slo    200 holds/s for 60 s. The rule from ADR 0005: no Redis in front
//          of the holds while p99 < 300 ms and 5xx < 0.1% here (409 counts
//          as a correct answer, not a failure).
//   ramp   200 -> 600 holds/s, to see where the path bends. Informational.
// slo and ramp hold a random seat among 5,000 and release it, so seats are
// not used up and the measured path stays "hold".
//
// Run with `make load` (rate limits off via load/compose.load.yml).
import http from 'k6/http';
import { check, fail, sleep } from 'k6';
import { Counter } from 'k6/metrics';
import exec from 'k6/execution';

const BASE = __ENV.BASE_URL || 'http://gateway:8080';
const BUYERS = Number(__ENV.BUYERS || 500);
const HOT = 100;
const ROWS = 25; // 25 rows x 200 seats = 5,000 floor seats
const PER_ROW = 200;

const hotCreated = new Counter('holds_hot_created');
const hotConflict = new Counter('holds_hot_conflict');
const hotOther = new Counter('holds_hot_other');

// 409 is the system working: the seat is taken.
http.setResponseCallback(http.expectedStatuses({ min: 200, max: 299 }, 409));

export const options = {
  setupTimeout: '5m',
  summaryTrendStats: ['min', 'med', 'avg', 'p(90)', 'p(95)', 'p(99)', 'max'],
  scenarios: {
    flash: { executor: 'per-vu-iterations', exec: 'flash', vus: BUYERS, iterations: 1, maxDuration: '30s' },
    slo: {
      executor: 'constant-arrival-rate', exec: 'holdAndRelease', startTime: '35s',
      rate: 200, timeUnit: '1s', duration: '60s', preAllocatedVUs: 200, maxVUs: 1000,
    },
    ramp: {
      executor: 'ramping-arrival-rate', exec: 'holdAndRelease', startTime: '100s',
      startRate: 200, timeUnit: '1s', preAllocatedVUs: 300, maxVUs: 2000,
      stages: [{ target: 600, duration: '60s' }, { target: 600, duration: '30s' }],
    },
  },
  thresholds: {
    // Correctness: one winner per hot seat, whatever the concurrency.
    holds_hot_created: ['count==100'],
    holds_hot_conflict: ['count==400'],
    holds_hot_other: ['count==0'],
    // The ADR 0005 rule, measured on the hold call only, at 200/s.
    'http_req_duration{scenario:slo,name:hold}': ['p(99)<300'],
    'http_req_failed{scenario:slo}': ['rate<0.001'],
  },
};

const json = { 'Content-Type': 'application/json' };

function must(res, status, what) {
  if (res.status !== status) fail(`${what}: ${res.status} ${res.body}`);
  return res;
}

function seatMap() {
  const floorRows = [];
  for (let r = 1; r <= ROWS; r++) floorRows.push({ label: `R${r}`, seats: PER_ROW });
  return {
    sections: [
      { id: 'hot', name: 'Front row', priceCents: 20000, rows: [{ label: 'H', seats: HOT }] },
      { id: 'floor', name: 'Floor', priceCents: 5000, rows: floorRows },
    ],
  };
}

export function setup() {
  const org = must(http.post(`${BASE}/v1/auth/token`, JSON.stringify({
    email: __ENV.ORGANIZER_EMAIL || 'organizer@ticketmesh.test',
    password: __ENV.ORGANIZER_PASSWORD || 'local-organizer-pass',
  }), { headers: json }), 200, 'organizer login').json('access_token');
  const auth = { ...json, Authorization: `Bearer ${org}` };

  const slug = `load-${Date.now()}`;
  const ev = must(http.post(`${BASE}/v1/events`, JSON.stringify({
    slug, name: 'Load test night', venue: { name: 'Teatro Sucre', city: 'Quito' },
    startsAt: '2027-06-01T20:00:00-05:00', currency: 'USD', seatMap: seatMap(),
    limits: { maxPerOrder: 10 },
  }), { headers: auth }), 201, 'create event').json('id');
  // No body, so no Content-Type: Fastify rejects an empty JSON body.
  must(http.post(`${BASE}/v1/events/${ev}/publish`, null, { headers: { Authorization: `Bearer ${org}` } }), 200, 'publish');
  for (let i = 0; i < 60; i++) {
    const seats = http.get(`${BASE}/v1/inventory/events/${ev}/seats`, {
      responseCallback: http.expectedStatuses(200, 404), // 404 until inventory has the seats
    });
    if (seats.status === 200) break;
    sleep(1);
  }

  // Buyers register in parallel batches. Each registration is an argon2id
  // hash with 19 MiB of memory: 25 at a time keeps auth near 0.5 GB.
  const BATCH = 25;
  const tokens = [];
  for (let start = 0; start < BUYERS; start += BATCH) {
    const batch = [];
    for (let i = start; i < Math.min(start + BATCH, BUYERS); i++) {
      batch.push({ email: `load-${slug}-${i}@ticketmesh.test`, password: 'a-long-buyer-password' });
    }
    http.batch(batch.map((c) => ['POST', `${BASE}/v1/auth/register`, JSON.stringify(c), { headers: json }]))
      .forEach((r, i) => { if (r.status !== 201) fail(`register ${start + i}: ${r.status} ${r.body}`); });
    http.batch(batch.map((c) => ['POST', `${BASE}/v1/auth/token`, JSON.stringify(c), { headers: json }]))
      .forEach((r) => tokens.push(must(r, 200, 'buyer login').json('access_token')));
  }
  return { ev, tokens };
}

function hold(data, token, seat, key) {
  return http.post(`${BASE}/v1/inventory/holds`, JSON.stringify({ eventId: data.ev, seatIds: [seat] }), {
    headers: { ...json, Authorization: `Bearer ${token}`, 'Idempotency-Key': key },
    tags: { name: 'hold' },
  });
}

// One iteration per buyer: buyers 0..499 map onto hot seats 1..100, 5 each.
// The iteration number, not the VU id: k6 numbers VUs across all scenarios,
// so a flash VU can have an id above 500 (and no token).
export function flash(data) {
  const n = exec.scenario.iterationInTest; // 0..BUYERS-1 in this scenario
  const seat = `hot-H-${(n % HOT) + 1}`;
  const res = hold(data, data.tokens[n], seat, `flash-${n}-${data.ev.slice(0, 8)}`);
  if (res.status === 201) hotCreated.add(1);
  else if (res.status === 409) hotConflict.add(1);
  else {
    // Neither a win nor "seat taken": keep the evidence in the summary.
    hotOther.add(1, { status: String(res.status) });
    console.warn(`flash: buyer ${n} seat ${seat} got ${res.status}: ${res.body}`);
  }
}

export function holdAndRelease(data) {
  const token = data.tokens[Math.floor(Math.random() * data.tokens.length)];
  const seat = `floor-R${1 + Math.floor(Math.random() * ROWS)}-${1 + Math.floor(Math.random() * PER_ROW)}`;
  const it = exec.scenario.iterationInTest;
  const res = hold(data, token, seat, `${exec.scenario.name}-${it}-${data.ev.slice(0, 8)}`);
  check(res, { 'hold answered 201 or 409': (r) => r.status === 201 || r.status === 409 });
  if (res.status === 201) {
    http.del(`${BASE}/v1/inventory/holds/${res.json('holdId')}`, null, {
      headers: { Authorization: `Bearer ${token}` }, tags: { name: 'release' },
    });
  }
}
