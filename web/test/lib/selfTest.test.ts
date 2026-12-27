import { describe, expect, it } from 'vitest';
import { isSelfTest, lookStyle, selfTestOf } from '../../src/lib/selfTest';
import type { TimelineItem } from '../../src/lib/useBoxTimeline';
import type { BoxMedia } from '../../src/api/types';

type EventItem = Extract<TimelineItem, { kind: 'event' }>;
const recording = (media: BoxMedia[], extra: Partial<EventItem> = {}): EventItem => ({
  kind: 'event', key: 'e2026shotscreen', at: '2026-12-10T08:00:00Z', text: '結帳', command: '', raw: false, ok: true,
  eventKind: 'shot', detail: 'record', note: '結帳：用商品兌換券付款', media, ...extra,
});
const video: BoxMedia = { kind: 'video', url: 'https://s3.test/rec.mp4', durationSec: 102 };
const step = (atMs: number, note: string, extra: Partial<Extract<BoxMedia, { kind: 'image' }>> = {}): BoxMedia => ({ kind: 'image', url: `https://s3.test/${atMs}.jpg`, atMs, note, ...extra });

describe('self test', () => {
  it('is the AI recording on the timeline, not its commands, screenshots or the person', () => {
    expect(isSelfTest(recording([video]))).toBe(true);
    expect(isSelfTest(recording([video], { detail: undefined }))).toBe(false);
    expect(isSelfTest(recording([], { eventKind: 'exec', detail: undefined }))).toBe(false);
    expect(isSelfTest(recording([video], { actor: 'human' }))).toBe(false);
    expect(isSelfTest({ kind: 'msg', key: 'm1', at: '2026-12-10T08:00:00Z', sender: 'agent', text: 'hi', images: [] })).toBe(false);
  });

  it('keeps the marked steps in order with what the AI wrote for each, leaving the video out', () => {
    const test = selfTestOf(recording([
      video,
      step(34000, '回訂單列表'),
      step(9400, '點「購買」', { detail: ['跳出確認框。', '付款方式是商品兌換券。'], looks: [{ x: 0.1, y: 0.5, w: 0.8, h: 0.2 }], width: 390, height: 844 }),
      { kind: 'image', url: 'https://s3.test/cover.jpg' },
    ], { setup: 'dev 測試帳號，手機 390×844' }));
    expect(test.title).toBe('結帳：用商品兌換券付款');
    expect(test.setup).toBe('dev 測試帳號，手機 390×844');
    expect(test.steps.map((s) => [s.title, s.text, s.looks.length, s.index])).toEqual([
      ['點「購買」', ['跳出確認框。', '付款方式是商品兌換券。'], 1, 2],
      ['回訂單列表', [], 0, 1],
    ]);
    expect(test.steps[0]).toMatchObject({ image: 'https://s3.test/9400.jpg', width: 390, height: 844 });
  });

  it('has the steps once the video expired, none for an old recording, and no setup until the AI wrote one', () => {
    expect(selfTestOf(recording([step(0, '打開購物車')])).steps).toHaveLength(1);
    expect(selfTestOf(recording([video])).steps).toEqual([]);
    expect(selfTestOf(recording([video])).setup).toBe('');
  });

  it('places a look as a share of the picture, kept inside it', () => {
    expect(lookStyle({ x: 0.1, y: 0.25, w: 0.5, h: 0.05 })).toEqual({ left: '10%', top: '25%', width: '50%', height: '5%' });
    expect(lookStyle({ x: -0.1, y: 0, w: 1.2, h: 0.1 })).toMatchObject({ left: '0%', width: '100%' });
  });
});
