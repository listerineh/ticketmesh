// k6 load test for the storefront's discovery reads (TicketStudio F4 slices a and c): the home
// page asks catalog for one city's upcoming events (C12), for the cities on sale (C13) and, once
// a visitor shares a location, for the events near it (C14); a visitor with no city reads every
// city's events (C12 without `city`).
//
//   setup      the admin creates a business; its member publishes 30 events in each of 10
//              cities, more than the home page's 24, so each first page answers with a cursor.
//              The cities are written with accents and capitals: the reads use their keys.
//              Each city's events have pins within 3 km of its centre, the centres 55 km apart.
//   by_city    100 reads a second of one city's first page, cities taken in turn.
//   all        30 reads a second of the first page of every city.
//   cities     30 reads a second of the cities on sale.
//   near       40 reads a second of the first page near a city's centre, 25 km around it.
//
// 200 public reads a second for 60 s, as the home page makes them. Thresholds (decision 9 of
// TicketStudio's SPEC-discovery.md, owner 2026-12-11): p95 <= 150 ms for the lists by city and
// <= 200 ms near a point; the other two reads are held to 150 ms. No errors.
//
// Run with `make load-discovery` (rate limits off via load/compose.load.yml).
import http from 'k6/http';
import { check, fail } from 'k6';

const BASE = __ENV.BASE_URL || 'http://gateway:8080';
const CITIES = 10;
const PER_CITY = 30;
const PAGE = 24;
const NEAR_PAGE = 20;

/** City c's centre: 0.5 degrees (55 km) apart, so a 25 km radius holds one city. */
const centre = (c) => ({ lat: -0.2 - c * 0.5, lng: -78.5 });

const rate = (r) => ({
  executor: 'constant-arrival-rate',
  rate: r,
  timeUnit: '1s',
  duration: '60s',
  preAllocatedVUs: 20,
  maxVUs: 100,
});

export const options = {
  setupTimeout: '5m',
  summaryTrendStats: ['min', 'med', 'avg', 'p(90)', 'p(95)', 'p(99)', 'max'],
  scenarios: {
    by_city: { ...rate(100), exec: 'byCity' },
    all: { ...rate(30), exec: 'all' },
    cities: { ...rate(30), exec: 'cities' },
    near: { ...rate(40), exec: 'near' },
  },
  thresholds: {
    'http_req_duration{name:events_by_city}': ['p(95)<=150'],
    'http_req_duration{name:events_all}': ['p(95)<=150'],
    'http_req_duration{name:cities}': ['p(95)<=150'],
    'http_req_duration{name:events_near}': ['p(95)<=200'],
    // A threshold over no samples passes: require the reads to have happened.
    'http_reqs{name:events_by_city}': ['count>5400'],
    'http_reqs{name:events_all}': ['count>1600'],
    'http_reqs{name:cities}': ['count>1600'],
    'http_reqs{name:events_near}': ['count>2100'],
    'http_req_failed{scenario:by_city}': ['rate==0'],
    'http_req_failed{scenario:all}': ['rate==0'],
    'http_req_failed{scenario:cities}': ['rate==0'],
    'http_req_failed{scenario:near}': ['rate==0'],
    // An arrival rate k6 could not keep up with would measure less than 200 reads a second.
    dropped_iterations: ['count==0'],
    checks: ['rate==1'],
  },
};

const json = { 'Content-Type': 'application/json' };

function must(res, status, what) {
  if (res.status !== status) fail(`${what}: ${res.status} ${res.body}`);
  return res;
}

function login(email, password) {
  return must(http.post(`${BASE}/v1/auth/token`, JSON.stringify({ email, password }), { headers: json }),
    200, `login ${email}`).json();
}

export function setup() {
  const admin = login(__ENV.ADMIN_EMAIL || 'admin@ticketmesh.test',
    __ENV.ADMIN_PASSWORD || 'local-admin-password').access_token;
  const run = Date.now().toString(36);
  const member = { email: `load-discovery-${run}@ticketmesh.test`, password: 'a-long-business-password' };
  must(http.post(`${BASE}/v1/admin/businesses`, JSON.stringify({ name: `Load discovery ${run}`, member }),
    { headers: { ...json, Authorization: `Bearer ${admin}` } }), 201, 'create business');
  const bearer = { Authorization: `Bearer ${login(member.email, member.password).access_token}` };
  const auth = { ...json, ...bearer };

  const keys = [];
  for (let c = 0; c < CITIES; c++) {
    // "Load São Ñ <run> <c>" is the city "load sao n <run> <c>" (the shared cityKey).
    const name = `Load São Ñ ${run} ${c}`;
    keys.push(`load sao n ${run} ${c}`);
    for (let e = 0; e < PER_CITY; e++) {
      const day = String(1 + (e % 28)).padStart(2, '0');
      const created = must(http.post(`${BASE}/v1/events`, JSON.stringify({
        slug: `load-discovery-${run}-${c}-${e}`,
        name: `Load show ${c}/${e}`,
        startsAt: `2030-0${1 + Math.floor(e / 28)}-${day}T20:00:00-05:00`,
        currency: 'USD',
        // Within 3 km of the centre: a ring of 0.001 degree (111 m) steps.
        venue: { name: 'Load hall', city: name, coordinates: { lat: centre(c).lat + e * 0.001, lng: centre(c).lng } },
        // Publishing asks for a priced layout and a purchase limit.
        seatMap: { sections: [{ id: 'floor', name: 'Floor', priceCents: 2000, rows: [{ label: 'A', seats: 10 }] }] },
        limits: { maxPerOrder: 4 },
      }), { headers: auth }), 201, `event ${c}/${e}`).json();
      // No body, so no JSON content type: catalog refuses an empty JSON body.
      must(http.post(`${BASE}/v1/events/${created.id}/publish`, null, { headers: bearer }), 200,
        `publish ${c}/${e}`);
    }
  }
  return { keys };
}

let turn = 0;

export function byCity(data) {
  const key = data.keys[turn++ % data.keys.length];
  const page = http.get(`${BASE}/v1/events?status=published&limit=${PAGE}&city=${encodeURIComponent(key)}`,
    { tags: { name: 'events_by_city' } });
  check(page, {
    'by city 200': (r) => r.status === 200,
    'a full page of that city and a cursor': (r) => r.status === 200 && r.json('items').length === PAGE &&
      !!r.json('nextCursor') && r.json('items.0.venue.city').startsWith('Load São Ñ'),
  });
}

export function all() {
  const page = http.get(`${BASE}/v1/events?status=published&limit=${PAGE}`, { tags: { name: 'events_all' } });
  check(page, {
    'all 200': (r) => r.status === 200,
    'a full page': (r) => r.status === 200 && r.json('items').length === PAGE,
  });
}

export function cities(data) {
  const res = http.get(`${BASE}/v1/events/cities`, { tags: { name: 'cities' } });
  check(res, {
    'cities 200': (r) => r.status === 200,
    'this run\'s cities, 30 events each': (r) => r.status === 200 &&
      data.keys.every((k) => r.json('items').some((c) => c.key === k && c.events === PER_CITY)),
  });
}

let nearTurn = 0;

export function near() {
  const { lat, lng } = centre(nearTurn++ % CITIES);
  const page = http.get(`${BASE}/v1/events/near?lat=${lat}&lng=${lng}&radiusKm=25`, { tags: { name: 'events_near' } });
  check(page, {
    'near 200': (r) => r.status === 200,
    'a full page, nearest first, and a next offset': (r) => {
      if (r.status !== 200) return false;
      const metres = r.json('items').map((e) => e.distanceMetres);
      return metres.length === NEAR_PAGE && r.json('nextOffset') === NEAR_PAGE && metres.every((m, i) => i === 0 || metres[i - 1] <= m);
    },
  });
}
