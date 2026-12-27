import { describe, expect, it } from 'vitest';
import { aiWaitingForYou, asleep, liveState, statusKey, stopConfirmKey } from '../../src/lib/boxStatus';

// The AI asked for a person with sandbox_takeover and nobody has taken over yet: say "AI is waiting for you", not "you are taking over".
describe('takeover label', () => {
  it('says the AI is waiting until someone takes it, and that you have it once you do', () => {
    const waiting = [{ boxId: 'b1', byHuman: false, status: 'waiting' }];
    expect(aiWaitingForYou('b1', waiting)).toBe(true);
    expect(statusKey('takeover', aiWaitingForYou('b1', waiting))).toBe('takeoverAiWaitingNoNote');
    expect(aiWaitingForYou('b1', [{ boxId: 'b1', byHuman: false, status: 'active' }])).toBe(false);
    expect(aiWaitingForYou('b1', [{ boxId: 'b1', byHuman: true, status: 'waiting' }])).toBe(false);
    expect(statusKey('takeover')).toBe('boxesStatusTakeover');
    expect(statusKey('frozen', true)).toBe('boxesStatusFrozen');
  });
});

// An archived box (put away after a day idle, cold snapshot kept): the card stays and says "archived"; like a frozen box it is asleep, and opening it wakes it (restored from the cold snapshot).
describe('archived boxes', () => {
  it('are labeled archived and treated as asleep, not stopped', () => {
    expect(statusKey('archived')).toBe('boxesStatusArchived');
    expect(liveState('archived')).toBe('frozen');
    expect(asleep('archived')).toBe(true);
    expect(asleep('frozen')).toBe(true);
    expect(asleep('ready')).toBe(false);
    expect(asleep('terminated')).toBe(false);
    expect(asleep(undefined)).toBe(false);
  });
});

// Close: a stopped box is archived for 7 days and comes back when opened; stopping an archived box again deletes it for good, so the confirm dialog must say it cannot be recovered.
describe('stop confirmation', () => {
  it('warns that closing an archived box deletes it for good, and that any other is archived', () => {
    expect(stopConfirmKey('archived')).toBe('boxesDeleteArchivedConfirm');
    expect(stopConfirmKey('ready')).toBe('boxesStopConfirm');
    expect(stopConfirmKey('frozen')).toBe('boxesStopConfirm');
    expect(stopConfirmKey('stopping')).toBe('boxesStopConfirm');
    expect(stopConfirmKey(undefined)).toBe('boxesStopConfirm');
  });
});
