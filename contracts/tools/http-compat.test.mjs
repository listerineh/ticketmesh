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

const message = () =>
  JSON.parse(readFileSync(new URL('../http/notifications.order-channel-message.v1.schema.json', import.meta.url), 'utf8'));
const notification = (schema) => schema.oneOf[1].properties.notification;

test("a new optional field inside a oneOf's option is compatible", () => {
  const after = message();
  notification(after).properties.note = { type: 'string' };
  assert.deepEqual(breakingChanges(message(), after), []);
});

test('any other change inside a oneOf, or to its options, is not', () => {
  const required = message();
  notification(required).properties.note = { type: 'string' };
  notification(required).required.push('note');
  assert.deepEqual(breakingChanges(message(), required), [
    '/oneOf/1/properties/notification/properties/note: added as required',
    '/oneOf/1/properties/notification/required: changed',
  ]);
  const removed = message();
  delete notification(removed).properties.orderId;
  const retyped = message();
  notification(retyped).properties.orderId = { type: 'number' };
  const fewer = message();
  fewer.oneOf.pop();
  const more = message();
  more.oneOf.push({ type: 'object' });
  const moved = message();
  moved.oneOf.reverse();
  const gone = message();
  delete gone.oneOf;
  for (const after of [removed, retyped, fewer, more, moved, gone]) assert.notDeepEqual(breakingChanges(message(), after), []);
});
