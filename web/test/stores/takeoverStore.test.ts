import { describe, expect, it, vi } from 'vitest';
// Reducer tests do not start the shared authenticated browser shell.
vi.mock('../../src/api/client', () => ({ api: {} }));
import { agentRequests, reduceTakeovers, takeoverTokenFromUrl } from '../../src/stores/takeoverStore';
import type { Takeover } from '../../src/api/types';

function takeover(id: string, overrides: Partial<Takeover> = {}): Takeover {
  return {
    id,
    boxId: `bx_${id}`,
    note: '',
    byHuman: false,
    requestedAt: '2026-09-16T00:00:00.000Z',
    expiresAt: '2026-09-16T00:30:00.000Z',
    status: 'waiting',
    takeoverUrl: `https://app.example.com/box/bx_${id}?t=tok_${id}`,
    viewers: 0,
    ...overrides,
  };
}

describe('reduceTakeovers', () => {
  it('replaces the list on snapshot, newest first, dropping finished ones', () => {
    const list = reduceTakeovers([], {
      type: 'snapshot',
      takeovers: [
        takeover('a', { requestedAt: '2026-09-16T00:00:00.000Z' }),
        takeover('b', { requestedAt: '2026-09-16T00:05:00.000Z' }),
        takeover('c', { status: 'returned' }),
      ],
    });
    expect(list.map((t) => t.id)).toEqual(['b', 'a']);
  });

  it('adds, updates and removes single takeovers', () => {
    let list = reduceTakeovers([takeover('a')], { type: 'takeover_requested', takeover: takeover('b', { requestedAt: '2026-09-16T01:00:00.000Z' }) });
    expect(list.map((t) => t.id)).toEqual(['b', 'a']);
    list = reduceTakeovers(list, { type: 'takeover_updated', takeover: takeover('a', { status: 'active', viewers: 2 }) });
    expect(list.find((t) => t.id === 'a')?.viewers).toBe(2);
    list = reduceTakeovers(list, { type: 'takeover_returned', id: 'b' });
    expect(list.map((t) => t.id)).toEqual(['a']);
    list = reduceTakeovers(list, { type: 'takeover_expired', id: 'a' });
    expect(list).toEqual([]);
  });
});

describe('takeoverTokenFromUrl', () => {
  it('reads box id and token from a takeover url', () => {
    expect(takeoverTokenFromUrl('https://app.example.com/box/bx_1?t=abc')).toEqual({ boxId: 'bx_1', token: 'abc' });
    expect(takeoverTokenFromUrl('/box/bx_1?t=abc')).toEqual({ boxId: 'bx_1', token: 'abc' });
    expect(takeoverTokenFromUrl('nope')).toBeNull();
  });
});

describe('agentRequests', () => {
  it('keeps only takeovers the agent asked for, not the ones a person started from the app', () => {
    const list = [takeover('a'), takeover('b', { byHuman: true }), takeover('c')];
    expect(agentRequests(list).map((t) => t.id)).toEqual(['a', 'c']);
  });
});
