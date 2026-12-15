import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { Ajv2020 } from 'ajv/dist/2020.js';
import addFormats from 'ajv-formats';
import { describe, expect, it } from 'vitest';
import type { CatalogEvent } from '../src/domain.js';
import { buildPublishedEnvelope } from '../src/events.js';
import { eventInput } from './fixtures.js';

// Producer side of the contract: what the catalog emits must validate
// against contracts/, the same file the inventory consumer tests against.
const contracts = fileURLToPath(new URL('../../contracts/events/', import.meta.url));
const schema = JSON.parse(readFileSync(`${contracts}catalog.event.published.v1.schema.json`, 'utf8'));
const example = JSON.parse(readFileSync(`${contracts}examples/catalog.event.published.v1.json`, 'utf8'));

const ajv = new Ajv2020({ allErrors: true, strict: true });
addFormats.default(ajv);
const validate = ajv.compile(schema);

function catalogEvent(): CatalogEvent {
  return {
    ...eventInput(),
    startsAt: '2027-03-15T01:00:00.000Z',
    id: '7c9e6679-7425-40de-944b-e07fc1f90ae7',
    status: 'published',
    version: 2,
    capacity: 30,
    createdBy: 'org-1',
    createdAt: '2027-01-01T00:00:00.000Z',
    updatedAt: '2027-01-01T00:00:00.000Z',
  };
}

describe('catalog.event.published v1 contract', () => {
  it('the envelope the catalog builds validates', () => {
    const env = buildPublishedEnvelope(catalogEvent(), new Date('2027-01-10T15:04:05Z'));
    expect(validate(env), JSON.stringify(validate.errors)).toBe(true);
  });

  it('carries the owning business when there is one, and still validates', () => {
    const env = buildPublishedEnvelope(catalogEvent(), new Date('2027-01-10T15:04:05Z'), 'biz-1');
    expect(env.data.businessId).toBe('biz-1');
    expect(validate(env), JSON.stringify(validate.errors)).toBe(true);
  });

  it('does not leak fields the contract does not define (name, venue, createdBy)', () => {
    const env = buildPublishedEnvelope(catalogEvent(), new Date());
    expect(Object.keys(env.data).sort()).toEqual(['capacity', 'currency', 'eventId', 'seatMap', 'slug', 'startsAt']);
  });

  it('the shared example validates (consumers decode the same file)', () => {
    expect(validate(example), JSON.stringify(validate.errors)).toBe(true);
  });

  it.each([
    ['unknown field', (e: Record<string, any>) => { e.data.venue = 'x'; }],
    ['wrong type', (e: Record<string, any>) => { e.type = 'ticketmesh.catalog.event.published.v2'; }],
    ['missing id', (e: Record<string, any>) => { delete e.id; }],
    ['bad currency', (e: Record<string, any>) => { e.data.currency = 'usd'; }],
  ])('rejects %s', (_name, mutate) => {
    const e = structuredClone(example);
    mutate(e);
    expect(validate(e)).toBe(false);
  });
});
