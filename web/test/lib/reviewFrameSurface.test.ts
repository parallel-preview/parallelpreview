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
});
