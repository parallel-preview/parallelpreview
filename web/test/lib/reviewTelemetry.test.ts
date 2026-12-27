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

  it('gives the product silence while the person talks to AI, without the product noticing', async () => {
    // Like a browser: enabled, clone and stop live on the prototype; real is whether sound actually goes in
    const real = new WeakMap<object, boolean>();
    class MediaStreamTrack {
      kind = 'audio'; readyState = 'live'; muted = false;
      constructor() { real.set(this, true); }
      get enabled() { return real.get(this)!; }
      set enabled(on: boolean) { real.set(this, on); }
      stop() { this.readyState = 'ended'; }
      clone() { const copy = new MediaStreamTrack(); real.set(copy, real.get(this)!); return copy; }
    }
    class MediaStream {
      constructor(private tracks: MediaStreamTrack[]) {}
      getAudioTracks() { return this.tracks; }
      clone() { return new MediaStream(this.tracks.map((track) => { const copy = new MediaStreamTrack(); real.set(copy, real.get(track)!); return copy; })); }
    }
    class MediaDevices { async getUserMedia() { return new MediaStream([new MediaStreamTrack()]); } }
    Object.entries({ MediaStreamTrack, MediaStream, MediaDevices }).forEach(([name, value]) => Object.defineProperty(window, name, { value, configurable: true }));
    Object.defineProperty(navigator, 'mediaDevices', { value: new MediaDevices(), configurable: true });
    new Function(REVIEW_TELEMETRY)();
    const win = window as Win & { __psbxReviewHear?: (on: boolean) => void };
    const status = () => win.__psbxReviewDrain!().at(-1)!;
    let told = 0;
    window.addEventListener('psbx-mic', () => { told++; });
    expect(status()).toMatchObject({ micSince: 0, hears: true });

    const before = Date.now();
    const stream = await navigator.mediaDevices.getUserMedia({ audio: true });
    const [track] = stream.getAudioTracks();
    expect(told).toBe(1);
    expect(status().micSince).toBeGreaterThanOrEqual(before);

    win.__psbxReviewHear!(false);
    expect(real.get(track)).toBe(false);
    expect(track.enabled).toBe(true);
    expect(status()).toMatchObject({ hears: false, mic: 1 });
    // Copies and tracks opened while silenced get nothing either; the product turning it off and on again lets no sound through
    const copies = [track.clone(), stream.clone().getAudioTracks()[0], (await navigator.mediaDevices.getUserMedia({ audio: true })).getAudioTracks()[0]];
    copies.forEach((copy) => { expect(real.get(copy)).toBe(false); expect(copy.enabled).toBe(true); });
    track.enabled = false;
    track.enabled = true;
    expect(real.get(track)).toBe(false);

    copies[0].enabled = false;
    win.__psbxReviewHear!(true);
    expect([track, ...copies].map((item) => real.get(item))).toEqual([true, false, true, true]);

    // Once the product turned off or stopped everything, it is not listening
    [track, copies[1]].forEach((item) => item.stop());
    expect(status().micSince).toBeGreaterThan(0);
    copies[2].enabled = false;
    expect(status()).toMatchObject({ micSince: 0, mic: 2 });
    expect(told).toBe(2);
  });
});
