import { describe, expect, it, vi } from 'vitest';
import type { ReviewRecording } from '../../src/shell';
import { sentSpeech } from '../../src/lib/reviewTalk';

const START = 1_760_000_000_000;
const recording = (events: unknown[], transcript: ReviewRecording['transcript']): ReviewRecording =>
  ({ id: 'r', startedAt: START, durationMs: 40_000, transcript, events });
const line = (startMs: number, endMs: number, text: string) => ({ startMs, endMs, text });

describe('who each line of a review was said to', () => {
  it('marks what was said to the product and leaves the rest for AI', () => {
    const tap = { kind: 'tap', at: START + 1_000 };
    const sent = sentSpeech(recording(
      [tap, { kind: 'talk', to: 'product', at: START + 10_000 }, { kind: 'talk', to: 'ai', at: START + 20_000 }, { kind: 'talk', to: 'product', at: START + 30_000 }],
      [line(2_000, 4_000, '字太小'), line(12_000, 14_000, '先看昨天的業績'), line(16_000, 17_000, ''), line(21_000, 24_000, '退貨放最上面'), line(31_000, 32_000, '那下一件呢')]));
    expect(sent.transcript).toEqual([
      line(2_000, 4_000, '字太小'),
      { ...line(12_000, 14_000, '先看昨天的業績'), to: 'product' },
      line(21_000, 24_000, '退貨放最上面'),
      { ...line(31_000, 32_000, '那下一件呢'), to: 'product' },
    ]);
    // The switches are already in the transcript; other activity is sent as usual
    expect(sent.events).toEqual([tap]);
  });

  it('a line that starts just before the switch counts for whoever heard most of it', () => {
    const sent = sentSpeech(recording([{ kind: 'talk', to: 'product', at: START }, { kind: 'talk', to: 'ai', at: START + 10_000 }], [line(9_900, 13_000, '這三格太大')]));
    expect(sent.transcript[0]).toEqual(line(9_900, 13_000, '這三格太大'));
  });

  it('recordings without any switch are sent as they are', () => {
    const plain = recording([{ kind: 'tap', at: START }], [line(0, 1_000, '好')]);
    expect(sentSpeech(plain)).toEqual({ transcript: plain.transcript, events: plain.events });
  });
});
