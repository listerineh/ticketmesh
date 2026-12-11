// k6 load test for the Studio's reads (TicketStudio Checkpoint F3, task F3-2): a business
// renews its session (C9) and reads the first page of its events (C11), as the Studio's list
// does on every visit.
//
//   setup   the admin creates 50 businesses (C8); each member logs in and keeps 25 drafts,
//           more than the Studio's page of 20, so each read answers with a cursor.
//   studio  50 businesses for 60 s, one virtual user each (a refresh token belongs to one
//           client): refresh, then GET /v1/business/events?limit=20 with the new access
//           token, twice a second each, about 100 refreshes and 100 reads a second in all.
//
// Thresholds (owner, 2026-12-11): refresh p95 ≤ 150 ms, list p95 ≤ 200 ms, no errors, and no
// session lost (a refused refresh would revoke its family).
//
// Run with `make load-studio` (rate limits off via load/compose.load.yml).
import http from 'k6/http';
import { check, fail, sleep } from 'k6';
import { Counter } from 'k6/metrics';

const BASE = __ENV.BASE_URL || 'http://gateway:8080';
const BUSINESSES = Number(__ENV.BUSINESSES || 50);
const DRAFTS = 25;
const PAGE = 20;

const sessionsLost = new Counter('studio_sessions_lost');

export const options = {
  setupTimeout: '5m',
  summaryTrendStats: ['min', 'med', 'avg', 'p(90)', 'p(95)', 'p(99)', 'max'],
  scenarios: {
    studio: { executor: 'constant-vus', exec: 'studio', vus: BUSINESSES, duration: '60s' },
  },
  thresholds: {
    'http_req_duration{name:refresh}': ['p(95)<=150'],
    'http_req_duration{name:business_events}': ['p(95)<=200'],
    // A threshold over no samples passes: require the calls to have happened (about 100/s).
    'http_reqs{name:refresh}': ['count>4000'],
    'http_reqs{name:business_events}': ['count>4000'],
    'http_req_failed{scenario:studio}': ['rate==0'],
    studio_sessions_lost: ['count==0'],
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
  const businesses = [];
  for (let b = 0; b < BUSINESSES; b++) {
    const member = { email: `load-studio-${run}-${b}@ticketmesh.test`, password: 'a-long-business-password' };
    must(http.post(`${BASE}/v1/admin/businesses`, JSON.stringify({ name: `Load studio ${run} ${b}`, member }),
      { headers: { ...json, Authorization: `Bearer ${admin}` } }), 201, `create business ${b}`);
    const pair = login(member.email, member.password);
    const auth = { ...json, Authorization: `Bearer ${pair.access_token}` };
    for (let d = 0; d < DRAFTS; d++) {
      must(http.post(`${BASE}/v1/events`, JSON.stringify({
        slug: `load-studio-${run}-${b}-${d}`,
        name: `Load draft ${d}`,
        startsAt: '2030-01-01T20:00:00-05:00',
        currency: 'USD',
      }), { headers: auth }), 201, `draft ${b}/${d}`);
    }
    businesses.push({ refreshToken: pair.refresh_token });
  }
  return { businesses };
}

// Each virtual user is one business's browser: its refresh token lives here between iterations.
let refreshToken;

export function studio(data) {
  if (!refreshToken) refreshToken = data.businesses[(__VU - 1) % data.businesses.length].refreshToken;

  const renewed = http.post(`${BASE}/v1/auth/refresh`, JSON.stringify({ refresh_token: refreshToken }),
    { headers: json, tags: { name: 'refresh' } });
  if (renewed.status !== 200) {
    sessionsLost.add(1);
    fail(`refresh: ${renewed.status} ${renewed.body}`);
  }
  const pair = renewed.json();
  refreshToken = pair.refresh_token;

  const page = http.get(`${BASE}/v1/business/events?limit=${PAGE}`,
    { headers: { Authorization: `Bearer ${pair.access_token}` }, tags: { name: 'business_events' } });
  check(page, {
    'list 200': (r) => r.status === 200,
    'a full page and a cursor': (r) => r.status === 200 && r.json('items').length === PAGE && !!r.json('nextCursor'),
  });
  sleep(0.5);
}
