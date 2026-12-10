import { describe, expect, it } from 'vitest';
import { owns } from '../src/domain.js';

describe('owns (ADR 0010)', () => {
  const ev = { createdBy: 'u-1', businessId: 'biz-1' };
  it('a member of the owning business owns the event, whoever created it', () => {
    expect(owns(ev, { userId: 'u-2', businessId: 'biz-1' })).toBe(true);
  });
  it('another business, or no business, does not', () => {
    expect(owns(ev, { userId: 'u-1', businessId: 'biz-2' })).toBe(false);
    expect(owns(ev, { userId: 'u-1' })).toBe(false);
  });
  it('an event from before businesses stays with its creator', () => {
    expect(owns({ createdBy: 'u-1' }, { userId: 'u-1' })).toBe(true);
    expect(owns({ createdBy: 'u-1' }, { userId: 'u-2', businessId: 'biz-1' })).toBe(false);
  });
});
