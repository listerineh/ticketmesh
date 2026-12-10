import type { EventCreate } from '../src/domain.js';

export function eventInput(overrides: Partial<EventCreate> = {}): EventCreate {
  return {
    slug: 'nebula-live-quito',
    name: 'Nebula Live',
    venue: { name: 'Coliseo Rumiñahui', city: 'Quito' },
    startsAt: '2027-03-14T20:00:00-05:00',
    currency: 'USD',
    seatMap: {
      sections: [
        { id: 'floor', name: 'Floor', priceCents: 12_000, rows: [{ label: 'A', seats: 10 }, { label: 'B', seats: 12 }] },
        { id: 'balcony', name: 'Balcony', priceCents: 6_000, rows: [{ label: 'A', seats: 8 }] },
      ],
    },
    // Publishing asks for a limit since F3 slice d.
    limits: { maxPerOrder: 10 },
    ...overrides,
  };
}

/** Layout v2: two seated blocks (an aisle, removed seats) and a standing zone. */
export function eventInputV2(overrides: Partial<EventCreate> = {}): EventCreate {
  return {
    slug: 'sample-band-live',
    name: 'Sample band live',
    venue: { name: 'Sample theatre', city: 'Cuenca' },
    startsAt: '2027-03-06T20:30:00-05:00',
    currency: 'USD',
    seatMap: {
      blocks: [
        {
          kind: 'seated',
          id: 'platea',
          name: 'Platea',
          priceCents: 3_500,
          rows: [
            { label: 'A', seats: 12, gaps: [6], removed: [1, 12] },
            { label: 'B', seats: 12, gaps: [6] },
          ],
        },
        { kind: 'standing', id: 'pista', name: 'Pista', priceCents: 1_500, capacity: 120 },
      ],
    },
    limits: { maxPerOrder: 6 },
    ...overrides,
  };
}

/** A C10 venue body: details and one saved layout, blocks without prices. */
export const venueInput = (over: Record<string, unknown> = {}) => ({
  name: 'Spec hall',
  address: 'Spec avenue 4',
  city: 'Quito',
  coordinates: { lat: -0.18, lng: -78.47 },
  layouts: [
    {
      id: 'standard',
      name: 'Standard',
      blocks: [
        { kind: 'seated', id: 'platea', name: 'Platea', rows: [{ label: 'A', seats: 12, gaps: [6], removed: [1] }] },
        { kind: 'standing', id: 'pista', name: 'Pista', capacity: 50 },
      ],
    },
  ],
  ...over,
});
