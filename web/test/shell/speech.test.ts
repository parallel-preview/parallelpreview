import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { createSentenceCutter, createSentenceSender, joinSpeech, reviewSpeech, type Sentence } from '../../src/shell/speech';

const batch = (level: number) => Int16Array.from({ length: 2400 }, (_, i) => (i % 2 ? 1 : -1) * level * 0x7fff);
const quiet = () => batch(0.001);
const loud = () => batch(0.2);

describe('createSentenceCutter', () => {
  const cutterOf = () => {
    const sentences: Sentence[] = [];
    const speaking: boolean[] = [];
    return { sentences, speaking, cutter: createSentenceCutter((on) => speaking.push(on), (sentence) => sentences.push(sentence)) };
  };
  const push = (cutter: { push: (pcm: Int16Array) => void }, make: () => Int16Array, count: number) => { for (let i = 0; i < count; i += 1) cutter.push(make()); };

  it('ends a sentence after a pause, keeping a little from before the first word', () => {
    const { sentences, speaking, cutter } = cutterOf();
    push(cutter, quiet, 10); push(cutter, loud, 10); push(cutter, quiet, 10); push(cutter, loud, 5); push(cutter, quiet, 7);
    expect(speaking).toEqual([true, false, true, false]);
    expect(sentences.map(({ startMs, endMs, pcm }) => [startMs, endMs, pcm.length / 2400])).toEqual([[700, 2700, 20], [2700, 4200, 15]]);
  });

  it('cut ends the sentence being said, and the next one starts after it', () => {
    const { sentences, cutter } = cutterOf();
    push(cutter, quiet, 5); push(cutter, loud, 5); cutter.cut();
    expect(cutter.ms()).toBe(1000);
    push(cutter, loud, 5); cutter.cut(); cutter.cut();
    expect(sentences.map(({ startMs, endMs }) => [startMs, endMs])).toEqual([[200, 1000], [1000, 1500]]);
  });

  it('ignores a click, and steady noise in the room', () => {
    const { sentences, cutter } = cutterOf();
    push(cutter, quiet, 5); push(cutter, loud, 1); push(cutter, quiet, 10);
    expect(sentences).toEqual([]);
    push(cutter, () => batch(0.03), 60);
    const before = sentences.length;
    push(cutter, () => batch(0.03), 60);
    expect(sentences.length).toBe(before);
  });

  it('cuts a sentence without a pause at 20 seconds', () => {
    const { sentences, cutter } = cutterOf();
    push(cutter, quiet, 5);
    for (let i = 0; i < 260; i += 1) cutter.push(i % 5 === 4 ? quiet() : loud());
    expect(sentences).toHaveLength(1);
    expect(sentences[0].pcm.length / 2400).toBe(200);
  });
});

class FakeSocket {
  static all: FakeSocket[] = [];
  static refuse = 0;
  sent: { type: string; audio?: string }[] = [];
  onopen?: () => void; onclose?: () => void; onerror?: () => void; onmessage?: (event: { data: string }) => void;
  constructor(readonly url: string) {
    FakeSocket.all.push(this);
    const refused = FakeSocket.refuse > 0;
    if (refused) FakeSocket.refuse -= 1;
    queueMicrotask(() => (refused ? this.onerror?.() : this.onopen?.()));
  }
  send(data: string) { this.sent.push(JSON.parse(data)); }
  close() { this.onclose?.(); }
  say(event: object) { this.onmessage?.({ data: JSON.stringify(event) }); }
  answer(item: string, transcript: string) { this.say({ type: 'conversation.item.input_audio_transcription.completed', item_id: item, transcript }); }
}

describe('createSentenceSender', () => {
  beforeEach(() => { FakeSocket.all = []; FakeSocket.refuse = 0; vi.stubGlobal('WebSocket', FakeSocket); vi.useFakeTimers(); });
  afterEach(() => { vi.useRealTimers(); vi.unstubAllGlobals(); });
  const sentence = (): Sentence => ({ pcm: loud(), startMs: 0, endMs: 100 });
  const senderOf = () => {
    const texts: string[] = [];
    const failed: string[] = [];
    const sender = createSentenceSender(async () => 'ws://server/v1/transcription?t=1', (turn) => texts.push(turn.text), (error) => failed.push(error.message));
    return { sender, texts, failed };
  };

  it('puts each text with its sentence whatever order they come back in', async () => {
    const { sender, texts } = senderOf();
    await sender.start();
    sender.send(sentence()); sender.send(sentence());
    const [socket] = FakeSocket.all;
    expect(socket.sent.map((event) => event.type)).toEqual(['input_audio_buffer.append', 'input_audio_buffer.commit', 'input_audio_buffer.append', 'input_audio_buffer.commit']);
    socket.say({ type: 'input_audio_buffer.committed', item_id: 'a' }); socket.say({ type: 'input_audio_buffer.committed', item_id: 'b' });
    expect(sender.waiting()).toBe(true);
    const done = sender.answered();
    socket.answer('b', 'and the color is off'); socket.answer('a', 'The button is too small');
    await done;
    expect(texts).toEqual(['and the color is off', 'The button is too small']);
    expect(sender.text()).toBe('The button is too small and the color is off');
  });

  it('sends the unanswered sentences again when the connection drops', async () => {
    const { sender, failed } = senderOf();
    await sender.start();
    sender.send(sentence()); sender.send(sentence());
    const [first] = FakeSocket.all;
    first.say({ type: 'input_audio_buffer.committed', item_id: 'a' }); first.answer('a', 'one');
    FakeSocket.refuse = 1;
    first.close();
    await vi.advanceTimersByTimeAsync(600);
    const again = FakeSocket.all[2];
    expect(again.sent).toHaveLength(2);
    again.say({ type: 'input_audio_buffer.committed', item_id: 'x' }); again.answer('x', 'two');
    expect(sender.text()).toBe('one two');
    expect(failed).toEqual([]);
  });

  it('gives up after a few tries and lets go of whoever waits', async () => {
    const { sender, failed } = senderOf();
    await sender.start();
    sender.send(sentence());
    FakeSocket.refuse = 99;
    FakeSocket.all[0].close();
    const done = sender.answered();
    await vi.advanceTimersByTimeAsync(10_000);
    await done;
    expect(failed).toHaveLength(1);
  });

  it('start rejects when the server has no speech to text', async () => {
    FakeSocket.refuse = 1;
    await expect(senderOf().sender.start()).rejects.toThrow();
  });
});

describe('reviewSpeech', () => {
  it('shows the sentence heard last and keeps every sentence', () => {
    const live = reviewSpeech.createLiveTranscript({ onChange: () => {} });
    live.activity('hearing');
    expect(live.waitingPreview()).toBe(true);
    live.item({ id: '2', startMs: 900, text: '顏色也不對', final: true });
    live.item({ id: '1', startMs: 0, text: '按鈕太小', final: true });
    expect(live.current()).toBe('顏色也不對');
    expect(live.text()).toBe('按鈕太小顏色也不對');
    expect(live.pendingItems().map((item) => item.id)).toEqual(['1', '2']);
  });

  it('joins scripts without spaces together', () => {
    expect(joinSpeech('按鈕', '太小')).toBe('按鈕太小');
    expect(joinSpeech('too', 'small')).toBe('too small');
    expect(joinSpeech('', 'small')).toBe('small');
  });
});
