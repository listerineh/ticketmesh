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
    ...overrides,
  };
}
