// Who sent a report: this device's guest id is generated once and the name counts only while this page is open; reports are labeled with the account name or the
// name a guest left, guests without a name are numbered in order of their first report, and the viewer's own reports are not labeled.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { guestFrom, guestId, guestName, guestNumbers, senderLabel, setGuestName, sendsAsGuest } from '../../src/lib/reportSender';

let stored: Map<string, string>;
beforeEach(() => {
  stored = new Map();
  vi.stubGlobal('localStorage', { getItem: (k: string) => stored.get(k) ?? null, setItem: (k: string, v: string) => { stored.set(k, v); }, removeItem: (k: string) => { stored.delete(k); } });
});
afterEach(() => vi.unstubAllGlobals());

describe('guest on this device', () => {
  it('keeps one guest number for this device', () => {
    const id = guestId();
    expect(id).toMatch(/^[a-f0-9]{32}$/);
    expect(guestId()).toBe(id);
    stored.set('psbx.guestId', 'not ok!');
    expect(guestId()).not.toBe('not ok!');
  });

  it('sends the name typed on this page, trimmed and at most 40 characters, and never stores it', () => {
    setGuestName('  小明  ');
    expect(guestName()).toBe('小明');
    expect(guestFrom()).toEqual({ guestId: guestId(), name: '小明' });
    setGuestName('長'.repeat(50));
    expect(guestName()).toBe('長'.repeat(40));
    expect([...stored.keys()]).toEqual(['psbx.guestId']);
    setGuestName('   ');
    expect(guestName()).toBe('');
    expect(guestFrom()).toEqual({ guestId: guestId() });
  });

  it('still sends without storage', () => {
    vi.stubGlobal('localStorage', { getItem: () => { throw new Error('blocked'); }, setItem: () => { throw new Error('blocked'); }, removeItem: () => {} });
    expect(guestId()).toBe('');
    expect(guestName()).toBe('');
  });

  it('counts no token and a review link as a guest, a member token as an account', () => {
    expect(sendsAsGuest('')).toBe(true);
    expect(sendsAsGuest('rv1.box1.rev1.1900000000.sig')).toBe(true);
    expect(sendsAsGuest('member-token')).toBe(false);
  });
});

describe('who sent it', () => {
  const t = (key: string, values?: Record<string, unknown>) => values ? `${key}(${Object.values(values).join(',')})` : key;
  it('names accounts and guests, numbering guests without a name by who sent first', () => {
    // Newest first, like messages
    const reports = [
      { from: { kind: 'guest' as const, guestId: 'g1' } },
      { from: { kind: 'guest' as const, guestId: 'g2' } },
      { from: { kind: 'guest' as const, guestId: 'g3', name: '小明' } },
      { from: { kind: 'guest' as const, guestId: 'g1' } },
      undefined,
    ];
    const numbers = guestNumbers(reports);
    expect([...numbers.entries()]).toEqual([['g1', 1], ['g2', 2]]);
    expect(senderLabel(reports[1].from, numbers, 't1', t)).toBe('reportFromGuestNumber(2)');
    expect(senderLabel(reports[2].from, numbers, 't1', t)).toBe('reportFromGuest(小明)');
    expect(senderLabel({ kind: 'guest' }, numbers, 't1', t)).toBe('reportFromGuestUnnamed');
    expect(senderLabel({ kind: 'account', tenantId: 't2', name: 'Bob' }, numbers, 't1', t)).toBe('reportFromAccount(Bob)');
    expect(senderLabel({ kind: 'account', tenantId: 't2' }, numbers, 't1', t)).toBe('reportFromAccountUnnamed');
    expect(senderLabel({ kind: 'account', tenantId: 't1', name: 'Run' }, numbers, 't1', t)).toBe('');
    expect(senderLabel(undefined, numbers, 't1', t)).toBe('');
  });
});
