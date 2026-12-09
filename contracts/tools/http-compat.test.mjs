import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { test } from 'node:test';
import { breakingChanges } from './http-compat.mjs';

const order = () => JSON.parse(readFileSync(new URL('../http/orders.order.v1.schema.json', import.meta.url), 'utf8'));

test('prose and a new optional field are compatible', () => {
  const after = order();
  after.description = 'Reworded.';
  after.properties.note = { type: 'string', description: 'new and optional' };
  assert.deepEqual(breakingChanges(order(), after), []);
});

test('a new required field, a removed field, a retyped field or a stricter rule is not', () => {
  const required = order();
  required.properties.note = { type: 'string' };
  required.required.push('note');
  const removed = order();
  delete removed.properties.currency;
  const retyped = order();
  retyped.properties.totalCents = { type: 'string' };
  const stricter = order();
  stricter.properties.seatIds.maxItems = 2;
  for (const after of [required, removed, retyped, stricter]) assert.notDeepEqual(breakingChanges(order(), after), []);
});

test('an enum value removed or added is a change', () => {
  const after = order();
  after.properties.status.enum = after.properties.status.enum.slice(1);
  assert.deepEqual(breakingChanges(order(), after), ['/properties/status/enum: changed']);
});
