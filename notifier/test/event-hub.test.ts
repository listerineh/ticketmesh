import { describe, expect, it } from 'vitest';
import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { EventHub, forwardAvailability } from '../src/event-hub.js';
import type { Socket } from '../src/hub.js';

const A = 'e0000000-0000-4000-8000-00000000000a';
const B = 'e0000000-0000-4000-8000-00000000000b';

function socket(open = true) {
  const sent: string[] = [];
  const s: Socket & { sent: string[]; closedWith?: number | undefined } = {
    readyState: open ? 1 : 3,
    sent,
    send: (d) => void sent.push(d),
    close: (code) => {
      s.closedWith = code;
    },
  };
  return s;
}

describe('EventHub', () => {
  it("sends an event's change to its sockets only, open ones", () => {
    const hub = new EventHub({ perIp: 4, perInstance: 100 });
    const a1 = socket();
    const a2 = socket(false);
    const b = socket();
    hub.add(A, '1.1.1.1', a1);
    hub.add(A, '2.2.2.2', a2);
    hub.add(B, '1.1.1.1', b);
    expect(hub.push(A, { type: 'availability', availability: { seq: 1 } })).toBe(1);
    expect(a1.sent).toEqual(['{"type":"availability","availability":{"seq":1}}']);
    expect(b.sent).toEqual([]);
    expect(hub.push('nobody-listens', {})).toBe(0);
  });

  it('caps sockets per client and event, and frees the place on remove', () => {
    const hub = new EventHub({ perIp: 2, perInstance: 100 });
    const [s1, s2, s3] = [socket(), socket(), socket()];
    expect(hub.add(A, '1.1.1.1', s1)).toBe(true);
    expect(hub.add(A, '1.1.1.1', s2)).toBe(true);
    expect(hub.admits(A, '1.1.1.1')).toBe(false);
    expect(hub.add(A, '1.1.1.1', s3)).toBe(false);
    expect(hub.admits(B, '1.1.1.1')).toBe(true); // another event
    expect(hub.admits(A, '2.2.2.2')).toBe(true); // another client
    hub.remove(A, '1.1.1.1', s1);
    hub.remove(A, '1.1.1.1', s1); // twice: counted once
    expect(hub.connections).toBe(1);
    expect(hub.add(A, '1.1.1.1', s3)).toBe(true);
  });

  it('caps sockets on the instance', () => {
    const hub = new EventHub({ perIp: 10, perInstance: 2 });
    hub.add(A, '1.1.1.1', socket());
    hub.add(B, '2.2.2.2', socket());
    expect(hub.admits(A, '3.3.3.3')).toBe(false);
    expect(hub.connections).toBe(2);
  });

  it('closes every socket with 1001 on shutdown', () => {
    const hub = new EventHub({ perIp: 4, perInstance: 100 });
    const s = socket();
    hub.add(A, '1.1.1.1', s);
    hub.closeAll();
    expect(s.closedWith).toBe(1001);
    expect(hub.connections).toBe(0);
  });
});

describe('forwardAvailability', () => {
  const example = readFileSync(fileURLToPath(new URL('../../contracts/events/examples/inventory.availability.changed.v1.json', import.meta.url)), 'utf8');
  const { data } = JSON.parse(example) as { data: { eventId: string } };

  it("acks a change and sends it to the event's pages", () => {
    const hub = new EventHub({ perIp: 4, perInstance: 100 });
    const s = socket();
    hub.add(data.eventId, '1.1.1.1', s);
    expect(forwardAvailability(hub, example, 'm1')).toEqual({ outcome: 'ack', messageId: 'm1', duplicate: false });
    expect(JSON.parse(s.sent[0]!)).toEqual({ type: 'availability', availability: data });
  });

  it('acks a change nobody is watching, and calls what never parses poison', () => {
    const hub = new EventHub({ perIp: 4, perInstance: 100 });
    expect(forwardAvailability(hub, example).outcome).toBe('ack');
    expect(forwardAvailability(hub, '{"specversion":"1.0"}').outcome).toBe('poison');
  });
});
