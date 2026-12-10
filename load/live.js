// k6 load test for an event's live channel (C3, TicketStudio task f3):
// 500 anonymous pages on one event's channel, gateway -> notifier sidecar ->
// notifier, while one buyer holds and releases a seat 10 times a second.
// Each hold or release is one numbered change that inventory publishes on
// core NATS and the notifier fans out to every page.
//
//   pages   500 sockets, open for 60 s. Each must see every change, in order,
//           with no gap in seq.
//   churn   from 15 s to 45 s: hold, then release, alternating every 100 ms
//           (300 changes). Its own socket times hold/release sent -> change
//           on the socket. Budget: p99 < 1 s (the e2e test's bar).
//
// Run with `make load-live` (rate limits off and the per-client socket cap
// raised via load/compose.load.yml: k6 is one client address).
import http from 'k6/http';
import { check, fail, sleep } from 'k6';
import { Counter, Trend } from 'k6/metrics';
import { setInterval, clearInterval, setTimeout } from 'k6/timers';
import { WebSocket } from 'k6/websockets';

const BASE = __ENV.BASE_URL || 'http://gateway:8080';
const WS = BASE.replace(/^http/, 'ws');
const PAGES = Number(__ENV.PAGES || 500);
const CHANGES = 300; // 30 s x 10 a second

const received = new Counter('live_changes_received');
const gaps = new Counter('live_seq_gaps');
const opened = new Counter('live_sockets_opened');
const delivery = new Trend('live_delivery', true);

export const options = {
  setupTimeout: '2m',
  summaryTrendStats: ['min', 'med', 'avg', 'p(90)', 'p(95)', 'p(99)', 'max'],
  scenarios: {
    pages: { executor: 'per-vu-iterations', exec: 'page', vus: PAGES, iterations: 1, maxDuration: '90s' },
    churn: { executor: 'per-vu-iterations', exec: 'churn', vus: 1, iterations: 1, startTime: '10s', maxDuration: '80s' },
  },
  thresholds: {
    live_sockets_opened: [`count==${PAGES + 1}`],
    // Every page saw every change: none lost, none twice.
    live_changes_received: [`count==${PAGES * CHANGES}`],
    live_seq_gaps: ['count==0'],
    live_delivery: ['p(99)<1000'],
    checks: ['rate==1'],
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
  const ev = must(http.post(`${BASE}/v1/events`, JSON.stringify({
    slug: `load-live-${Date.now()}`,
    name: 'Load test: live channel',
    venue: { name: 'Load hall', city: 'Quito' },
    startsAt: '2030-01-01T20:00:00-05:00',
    currency: 'USD',
    seatMap: { blocks: [{ kind: 'seated', id: 'sala', name: 'Sala', priceCents: 4000, rows: [{ label: 'A', seats: 20 }] }] },
    limits: { maxPerOrder: 10 },
  }), { headers: { ...json, Authorization: `Bearer ${org}` } }), 201, 'create event').json('id');
  must(http.post(`${BASE}/v1/events/${ev}/publish`, null, { headers: { Authorization: `Bearer ${org}` } }), 200, 'publish');
  for (let i = 0; i < 60 && http.get(`${BASE}/v1/inventory/events/${ev}/availability`, {
    responseCallback: http.expectedStatuses(200, 404),
  }).status !== 200; i++) sleep(0.5);

  const buyer = { email: `load-live-${Date.now()}@ticketmesh.test`, password: 'a-long-buyer-password' };
  must(http.post(`${BASE}/v1/auth/register`, JSON.stringify(buyer), { headers: json }), 201, 'register');
  const token = must(http.post(`${BASE}/v1/auth/token`, JSON.stringify(buyer), { headers: json }), 200, 'login').json('access_token');
  return { ev, token };
}

function channel(ev, counted, onChange) {
  const ws = new WebSocket(`${WS}/v1/notifications/events/${ev}/ws`);
  let last = null;
  ws.onopen = () => opened.add(1);
  ws.onmessage = (e) => {
    const m = JSON.parse(e.data);
    if (m.type !== 'availability') return;
    const a = m.availability;
    if (last !== null && a.seq !== last + 1) gaps.add(1);
    last = a.seq;
    if (counted) received.add(1);
    onChange(a);
  };
  ws.onerror = (e) => console.warn(`socket error: ${e.error}`);
  return ws;
}

export function page({ ev }) {
  const ws = channel(ev, true, () => {});
  setTimeout(() => ws.close(), 60_000);
}

// Holds and releases one seat; its own socket (not counted in
// live_changes_received, which is the pages') times each change's arrival.
export function churn({ ev, token }) {
  const auth = { ...json, Authorization: `Bearer ${token}` };
  const sent = new Map(); // "seat|state" -> when the request left
  const ws = channel(ev, false, (a) => {
    for (const [seat, state] of Object.entries(a.seats)) {
      const t0 = sent.get(`${seat}|${state}`);
      if (t0 !== undefined) {
        delivery.add(Date.now() - t0);
        sent.delete(`${seat}|${state}`);
      }
    }
  });
  let n = 0;
  let holdId = null;
  ws.onopen = () => {
    opened.add(1);
    const tick = setInterval(() => {
      if (n >= CHANGES) {
        clearInterval(tick);
        setTimeout(() => ws.close(), 5_000); // let the last changes arrive
        return;
      }
      const seat = `sala-A-${(Math.floor(n / 2) % 20) + 1}`;
      if (holdId === null) {
        sent.set(`${seat}|held`, Date.now());
        const r = http.post(`${BASE}/v1/inventory/holds`, JSON.stringify({ eventId: ev, seatIds: [seat] }), {
          headers: { ...auth, 'Idempotency-Key': `live-${n}-${ev.slice(0, 8)}` }, tags: { name: 'hold' },
        });
        check(r, { 'hold 201': (x) => x.status === 201 });
        holdId = r.json('holdId');
      } else {
        sent.set(`${seat}|available`, Date.now());
        const r = http.del(`${BASE}/v1/inventory/holds/${holdId}`, null, { headers: auth, tags: { name: 'release' } });
        check(r, { 'release 2xx': (x) => x.status >= 200 && x.status < 300 });
        holdId = null;
      }
      n++;
    }, 100);
  };
}
