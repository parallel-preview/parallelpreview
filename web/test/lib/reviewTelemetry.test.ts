// @vitest-environment jsdom
// The script injected into the product page: each batch of action records ends with a page state entry, and audio capture is handed back to the product page untouched.
import { afterEach, describe, expect, it } from 'vitest';
import { REVIEW_TELEMETRY } from '../../src/lib/reviewTelemetry';

type Win = Window & { __psbxReviewDrain?: () => Array<Record<string, unknown>>; __psbxReviewAdd?: unknown };

describe('review telemetry page status', () => {
  afterEach(() => {
    const win = window as Win;
    delete win.__psbxReviewDrain;
    delete win.__psbxReviewAdd;
  });

  it('ends every drain with the page status and counts the microphone the page opened', async () => {
    const track = { kind: 'audio', readyState: 'live', muted: true };
    const stream = { getTracks: () => [track], getAudioTracks: () => [track] };
    // As in WebKit: getUserMedia lives on MediaDevices.prototype
    class MediaDevices { async getUserMedia() { return stream; } }
    Object.defineProperty(window, 'MediaDevices', { value: MediaDevices, configurable: true });
    Object.defineProperty(navigator, 'mediaDevices', { value: new MediaDevices(), configurable: true });
    new Function(REVIEW_TELEMETRY)();
    expect(await navigator.mediaDevices.getUserMedia({ audio: true })).toBe(stream);
    document.body.click();
    const events = (window as Win).__psbxReviewDrain!();
    expect(events[0]).toMatchObject({ kind: 'tap', target: 'body' });
    expect(events[events.length - 1]).toMatchObject({ kind: 'psbx-status', vis: 'visible', mic: 1, micMuted: 1, path: '/' });
    expect(events[events.length - 1].nodes).toBeGreaterThan(0);
    // No longer counted once audio capture stops
    track.readyState = 'ended';
    expect((window as Win).__psbxReviewDrain!()).toEqual([expect.objectContaining({ kind: 'psbx-status', mic: 0 })]);
  });
});
