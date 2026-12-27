import { describe, expect, it } from 'vitest';
import {
  POLISH_OFF_KEY, SCREEN_CHARS, boxScreen, editContext, polishAvailable, polishEnabled,
  screenContext, setPolishEnabled, timelineSteps, type PolishRequest,
} from '../../../src/lib/voice/polish';
import { activateReviewAccess } from '../../../src/lib/reviewAccess';
import type { TimelineItem } from '../../../src/lib/useBoxTimeline';

describe('editContext', () => {
  it('leaves out an empty box name or screen', () => {
    expect(editContext({}, '')).toEqual({ app: 'ParallelPreview', window: undefined, screen: undefined, field: { editable: true, before: '' } });
  });
});

describe('box context', () => {
  const items: TimelineItem[] = [
    { kind: 'msg', key: 'm1', at: '1', sender: 'human', text: '先跑測試', images: [] },
    { kind: 'event', key: 'e1', at: '2', text: '執行  npm test', command: 'npm test', raw: true, ok: true },
    { kind: 'msg', key: 'm2', at: '3', sender: 'agent', text: '測試\n都過了', images: [] },
  ];

  it('lists recent steps one per line with who said what', () => {
    expect(timelineSteps(items)).toEqual(['Person: 先跑測試', '- 執行 npm test', 'AI: 測試 都過了']);
    expect(timelineSteps(items, 1)).toEqual(['AI: 測試 都過了']);
  });

  it('keeps the goal and the latest steps within 1,500 characters', () => {
    const steps = Array.from({ length: 40 }, (_, i) => `- 第 ${i} 步 ${'很長'.repeat(30)}`);
    const screen = boxScreen({ goal: '把箱子頁改成兩欄', steps });
    expect(screen.length).toBeLessThanOrEqual(SCREEN_CHARS);
    expect(screen.startsWith('Goal of this work: 把箱子頁改成兩欄\n')).toBe(true);
    expect(screen.endsWith(steps[39])).toBe(true);
    expect(boxScreen({})).toBe('');
    expect(boxScreen({ goal: '只有目標' })).toBe('Goal of this work: 只有目標');
  });

  it('adds the text read off the takeover screen, both parts kept within 1,500 characters', () => {
    expect(screenContext({ goal: '上架', steps: ['- 開 App'] })).toBe('Goal of this work: 上架\nRecent steps:\n- 開 App');
    expect(screenContext({ goal: '上架', seen: '額滿\n候補' })).toBe('Goal of this work: 上架\nWords on the screen:\n額滿\n候補');
    const steps = Array.from({ length: 40 }, (_, i) => `- 第 ${i} 步 ${'很長'.repeat(30)}`);
    const seen = '畫面'.repeat(600);
    const screen = screenContext({ goal: '把箱子頁改成兩欄', steps, seen });
    expect(screen.length).toBeLessThanOrEqual(SCREEN_CHARS);
    expect(screen).toContain('Goal of this work');
    expect(screen.endsWith('畫面畫面')).toBe(true);
    expect(screen).toContain(steps[39]);
  });
});

describe('polish switch', () => {
  it('is on by default and remembers being turned off', () => {
    const store = new Map<string, string>();
    const storage = { getItem: (k: string) => store.get(k) ?? null, setItem: (k: string, v: string) => void store.set(k, v), removeItem: (k: string) => void store.delete(k) };
    expect(polishEnabled(storage)).toBe(true);
    setPolishEnabled(false, storage);
    expect(store.get(POLISH_OFF_KEY)).toBe('1');
    expect(polishEnabled(storage)).toBe(false);
    setPolishEnabled(true, storage);
    expect(polishEnabled(storage)).toBe(true);
  });

  it('stays on when storage throws', () => {
    const broken = { getItem: () => { throw new Error('blocked'); }, setItem: () => { throw new Error('blocked'); }, removeItem: () => { throw new Error('blocked'); } };
    expect(polishEnabled(broken)).toBe(true);
    expect(() => setPolishEnabled(false, broken)).not.toThrow();
    expect(polishEnabled(null)).toBe(true);
  });
});

describe('polishAvailable', () => {
  it('only polishes for a signed-in member, not for review links or takeover tokens', () => {
    expect(polishAvailable('member-session')).toBe(true);
    expect(polishAvailable('')).toBe(false);
    expect(polishAvailable('v1.bx_1.123.sig')).toBe(false);
    expect(polishAvailable('rv1.bx_1.rv_1.123.sig')).toBe(false);
    activateReviewAccess({ boxId: 'bx_1', reviewId: 'rv_1', token: 'rv1.bx_1.rv_1.123.sig' });
    try {
      expect(polishAvailable('member-session')).toBe(false);
    } finally {
      activateReviewAccess(null);
    }
  });
});
