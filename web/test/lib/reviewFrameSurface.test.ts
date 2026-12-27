// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { BoxSummary } from '../../src/api/types';
import { reviewSurface } from '../../src/lib/reviewSurface';

// "Use it" in an ordinary browser (frameSurface): the product opens in an iframe, and each page it loads greets the ParallelPreview page.
vi.mock('../../src/lib/platform', () => ({ currentPlatform: 'web' }));
vi.mock('../../src/lib/nativeReview', () => ({ nativeReviewAvailable: () => false, rectOf: vi.fn(), nativeReview: {} }));

const SCENE = 'https://abc-k3y.box.example.com';
const PUBLIC_PAGE = 'https://abc-k3y-5174.box.example.com';
const box = {
  id: 'abc',
  sceneUrl: `${SCENE}/`,
  services: [
    { name: 'app', port: 5173, web: true, url: `${SCENE}/` },
    { name: 'site', port: 5174, web: true, url: `${PUBLIC_PAGE}/` },
  ],
} as BoxSummary;
const hello = { psbx: 'review-app', type: 'hello' };
const stage = { getBoundingClientRect: () => ({ left: 0, top: 0, width: 390, height: 600 }) } as unknown as HTMLElement;

const productFrame = () => document.querySelector<HTMLIFrameElement>('[data-testid="review-product-frame"]')!;
// The iframe moved to the page at url and finished loading: the browser fires load on the iframe
const pageLoads = (frame: HTMLIFrameElement) => frame.dispatchEvent(new Event('load'));
// That page's review-capture.js says hello
const pageSays = (frame: HTMLIFrameElement, origin: string, data: unknown) =>
  window.dispatchEvent(new MessageEvent('message', { data, origin, source: frame.contentWindow }));

describe('browser review: the product page in an iframe', () => {
  beforeEach(() => { vi.stubGlobal('ResizeObserver', class { observe() {} disconnect() {} }); });
  afterEach(() => { vi.unstubAllGlobals(); vi.useRealTimers(); document.body.innerHTML = ''; });

  it('opens the product address as it is; only boxes with the old loader (reviewBar) get the review fragment', async () => {
    const surface = reviewSurface(box);
    await surface.open(stage, `${PUBLIC_PAGE}/#/pricing`);
    expect(productFrame().src).toBe(`${PUBLIC_PAGE}/#/pricing`);
    await surface.close();

    const old = reviewSurface({ ...box, reviewBar: true });
    await old.open(stage, `${PUBLIC_PAGE}/`);
    expect(productFrame().src).toBe(`${PUBLIC_PAGE}/#psbx-review=frame&psbx-app=${encodeURIComponent(window.location.origin)}`);
    await old.close();
  });

  it('greets every page the iframe loads, only toward the addresses of this box', async () => {
    const surface = reviewSurface(box);
    await surface.open(stage, `${PUBLIC_PAGE}/`);
    const frame = productFrame();
    const postMessage = vi.spyOn(frame.contentWindow!, 'postMessage').mockImplementation(() => {});
    pageLoads(frame);
    expect(postMessage.mock.calls).toEqual([[hello, SCENE], [hello, PUBLIC_PAGE]]);
    // The product moves to another of the box's services (a different domain): the new page says hello too
    postMessage.mockClear();
    pageLoads(frame);
    expect(postMessage.mock.calls).toEqual([[hello, SCENE], [hello, PUBLIC_PAGE]]);
    await surface.close();
  });

  it('a page on another service of the box answers and takes the screenshots from then on', async () => {
    const surface = reviewSurface(box);
    await surface.open(stage, `${PUBLIC_PAGE}/`);
    const frame = productFrame();
    const postMessage = vi.spyOn(frame.contentWindow!, 'postMessage').mockImplementation(() => {});
    const seen: boolean[] = [];
    surface.watchPage?.((missing) => seen.push(missing));
    pageLoads(frame);
    pageSays(frame, PUBLIC_PAGE, { psbx: 'review-page', type: 'hello', features: ['laser'] });
    expect(postMessage).toHaveBeenLastCalledWith(hello, PUBLIC_PAGE);

    // A public page links to the app (another service) through "Go to sign in": once that page loads and says hello, screenshots are taken from it
    pageLoads(frame);
    pageSays(frame, SCENE, { psbx: 'review-page', type: 'hello', features: ['laser'] });
    postMessage.mockClear();
    const shot = surface.source().snapshot();
    const [request, target] = postMessage.mock.calls[0] as [{ type: string; id: string }, string];
    expect(request.type).toBe('shot');
    expect(target).toBe(SCENE);
    const image = new Blob(['png'], { type: 'image/png' });
    pageSays(frame, SCENE, { psbx: 'review-page', type: 'shot', id: request.id, image });
    await expect(shot).resolves.toBe(image);
    expect(seen).toEqual([false]);
    await surface.close();
  });

  it('reports the page missing when a loaded page never answers (outside the box, or a box without the loader)', async () => {
    vi.useFakeTimers();
    const surface = reviewSurface(box);
    await surface.open(stage, `${PUBLIC_PAGE}/`);
    const frame = productFrame();
    vi.spyOn(frame.contentWindow!, 'postMessage').mockImplementation(() => {});
    const seen: boolean[] = [];
    surface.watchPage?.((missing) => seen.push(missing));
    pageLoads(frame);
    vi.advanceTimersByTime(10_000);
    expect(seen).toEqual([false, true]);
    await expect(surface.source().snapshot()).rejects.toThrow('Product page not connected');
    await surface.close();
  });

  it('ignores answers from addresses outside the box', async () => {
    const surface = reviewSurface(box);
    await surface.open(stage, `${PUBLIC_PAGE}/`);
    const frame = productFrame();
    vi.spyOn(frame.contentWindow!, 'postMessage').mockImplementation(() => {});
    pageLoads(frame);
    pageSays(frame, 'https://accounts.example.com', { psbx: 'review-page', type: 'hello' });
    await expect(surface.source().snapshot()).rejects.toThrow('Product page not connected');
    await surface.close();
  });

  it('only the page the person is using gets the microphone, for the opened address alone; never the camera or location', async () => {
    const surface = reviewSurface(box);
    void surface.preload(`${PUBLIC_PAGE}/`);
    const ahead = productFrame();
    expect(ahead.allow).toBe('clipboard-write; fullscreen');

    // Whether it may listen is fixed when it loads: "use it" swaps in another copy and removes the hidden one
    await surface.open(stage, `${PUBLIC_PAGE}/`);
    const used = productFrame();
    expect(used).not.toBe(ahead);
    expect(ahead.isConnected).toBe(false);
    expect(used.allow).toBe(`clipboard-write; fullscreen; microphone ${PUBLIC_PAGE}`);
    expect(document.querySelectorAll('iframe')).toHaveLength(1);
    await surface.close();
  });

  it('leaving hides the page at once, takes its last recorded changes, then closes it; coming back opens a new one', async () => {
    vi.useFakeTimers();
    const surface = reviewSurface({ ...box, replayRender: true } as BoxSummary);
    await surface.open(stage, `${PUBLIC_PAGE}/`);
    const frame = productFrame();
    vi.spyOn(frame.contentWindow!, 'postMessage').mockImplementation(() => {});
    pageLoads(frame);
    pageSays(frame, PUBLIC_PAGE, { psbx: 'review-page', type: 'hello', features: [] });

    surface.beforeStop();
    surface.park();
    expect(document.querySelector('[data-testid="review-product-layer"]')!.hasAttribute('inert')).toBe(true);
    pageSays(frame, PUBLIC_PAGE, { psbx: 'review-page', type: 'replay', events: [{ type: 3 }] });
    vi.advanceTimersByTime(400);
    expect(document.querySelector('iframe')).toBeNull();
    expect(surface.preloaded(`${PUBLIC_PAGE}/`)).toBe(false);
    await expect(surface.source().replay!()).resolves.toEqual([{ type: 3 }]);

    await surface.open(stage, `${PUBLIC_PAGE}/`);
    expect(productFrame()).not.toBe(frame);
    expect(productFrame().allow).toContain(`microphone ${PUBLIC_PAGE}`);
    await surface.close();
  });

  it('coming back before the page has closed keeps the new page', async () => {
    vi.useFakeTimers();
    const surface = reviewSurface(box);
    await surface.open(stage, `${PUBLIC_PAGE}/`);
    surface.park();
    await surface.open(stage, `${PUBLIC_PAGE}/`);
    vi.advanceTimersByTime(1_000);
    expect(productFrame()?.isConnected).toBe(true);
    await surface.close();
  });

  it('entering while the page is still loading: the next page in line waits for the one the person is using', async () => {
    const surface = reviewSurface(box);
    let done = false;
    const ahead = surface.preload(`${PUBLIC_PAGE}/`).then(() => { done = true; });
    await surface.open(stage, `${PUBLIC_PAGE}/`);
    await new Promise((resolve) => setTimeout(resolve));
    expect(done).toBe(false);
    pageLoads(productFrame());
    await ahead;
    expect(done).toBe(true);
    await surface.close();
  });

  it('says when the product starts listening, and gives every new page the silence chosen now', async () => {
    const surface = reviewSurface(box);
    const since: number[] = [];
    surface.watchMic((value) => since.push(value));
    await surface.open(stage, `${PUBLIC_PAGE}/`);
    const frame = productFrame();
    const postMessage = vi.spyOn(frame.contentWindow!, 'postMessage').mockImplementation(() => {});
    const status = (value: object) => pageSays(frame, PUBLIC_PAGE, { psbx: 'review-page', type: 'events', events: [{ kind: 'psbx-status', ...value }] });
    const hear = (on: boolean) => [{ psbx: 'review-app', type: 'hear', on }, PUBLIC_PAGE];
    pageLoads(frame);
    pageSays(frame, PUBLIC_PAGE, { psbx: 'review-page', type: 'hello', features: [] });
    // An older review-capture.js can't reach the microphone: the product is never said to be listening
    status({ mic: 1 });
    expect(since).toEqual([0]);
    status({ mic: 1, micSince: 5_000, hears: true });
    expect(since).toEqual([0, 5_000]);

    postMessage.mockClear();
    surface.hear(false);
    status({ mic: 1, micSince: 5_000, hears: false });
    expect(postMessage.mock.calls).toEqual([hear(false)]);

    // Another page: the microphone went with the previous page; the new page can still hear, so say it again
    pageLoads(frame);
    expect(since).toEqual([0, 5_000, 0]);
    pageSays(frame, PUBLIC_PAGE, { psbx: 'review-page', type: 'hello', features: [] });
    postMessage.mockClear();
    status({ mic: 0, micSince: 0, hears: true });
    expect(postMessage.mock.calls).toEqual([hear(false)]);
    await surface.close();
  });
});
