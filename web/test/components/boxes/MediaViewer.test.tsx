// @vitest-environment jsdom
// Enlarged view: the AI self-test set (testSet) steps only through each step's screenshot, no recordings; page dots below jump straight to a step,
// and the green boxes scale with the image. Opened from anywhere else it steps through recordings and screenshots, with "N of M" below.
// Top left shows the step's title and time, below the image its description (detail); the report button is top right and works once the image has loaded.
import { act, createElement } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { BoxEvent } from '../../../src/api/types';

vi.mock('../../../src/i18n/react', async (importOriginal) => ({ ...(await importOriginal<object>()), useTranslation: () => ({ t: (key: string, o?: { n?: number; total?: number }) => (o?.n ? `${key}:${o.n}${o.total ? `/${o.total}` : ''}` : key), i18n: { language: 'en' } }) }));
const frame = vi.hoisted(() => ({ ready: false }));
vi.mock('../../../src/components/boxes/FrameReport', () => ({ useFrameReport: () => ({ open: vi.fn(), editor: null, error: '', active: false, ready: frame.ready }) }));
vi.mock('../../../src/components/boxes/MediaDownloadButton', () => ({ MediaDownloadButton: () => null }));

let root: Root;
let container: HTMLDivElement;
let resized: (() => void)[];
beforeEach(() => {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  resized = [];
  vi.stubGlobal('ResizeObserver', class { constructor(cb: () => void) { resized.push(cb); } observe() {} disconnect() {} });
  vi.stubGlobal('fetch', vi.fn(async () => new Response(new Blob(['jpg'], { type: 'image/jpeg' }))));
  URL.createObjectURL = vi.fn(() => `blob:${Math.random()}`);
  URL.revokeObjectURL = vi.fn();
  container = document.createElement('div');
  document.body.append(container);
  root = createRoot(container);
});
afterEach(async () => {
  await act(async () => root.unmount());
  container.remove();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  frame.ready = false;
});

const test: BoxEvent = {
  at: '2026-12-14T15:11:38Z', kind: 'shot', summary: 'screen', detail: 'record', ok: true, note: '套用範本',
  media: [
    { kind: 'video', url: 'https://s3.test/rec.mp4', durationSec: 78 },
    { kind: 'image', url: 'https://s3.test/1.jpg', atMs: 3600, note: '打開 App，CEO 開場', width: 390, height: 844, detail: ['每一格右上角是負責人頭像。', '打開發文員的對話，不會自動送出。'] },
    { kind: 'image', url: 'https://s3.test/2.jpg', atMs: 7200, note: 'CEO 問事業怎麼做', width: 390, height: 844, looks: [{ x: 0.1, y: 0.5, w: 0.5, h: 0.1 }] },
    { kind: 'image', url: 'https://s3.test/3.jpg', atMs: 15600, note: '出套用範本卡', width: 390, height: 844 },
  ],
};
const key = (index: number) => `e${test.at}${test.kind}${test.summary}#${index}`;

async function render(testSet: boolean, start = key(1)) {
  const { MediaViewer } = await import('../../../src/components/boxes/MediaViewer');
  await act(async () => root.render(createElement(MediaViewer, { steps: [test], start, onClose: vi.fn(), testSet })));
  await act(async () => {});
}
const q = (id: string) => container.querySelector<HTMLElement>(`[data-testid="${id}"]`);
const dots = () => [...container.querySelectorAll<HTMLButtonElement>('[data-testid="media-viewer-dots"] button')];
const caption = () => q('media-viewer-caption')!.firstElementChild!.textContent;

async function loadImage(width: number, height: number, room: { w: number; h: number }) {
  const img = q('media-viewer-image') as HTMLImageElement;
  const area = img.parentElement!.parentElement!;
  Object.defineProperty(area, 'clientWidth', { value: room.w, configurable: true });
  Object.defineProperty(area, 'clientHeight', { value: room.h, configurable: true });
  Object.defineProperty(img, 'naturalWidth', { value: width, configurable: true });
  Object.defineProperty(img, 'naturalHeight', { value: height, configurable: true });
  await act(async () => { resized.forEach((cb) => cb()); img.dispatchEvent(new Event('load')); });
  return img.parentElement!;
}

describe('MediaViewer test set', () => {
  it('goes through the step pictures only, with page dots instead of the counter', async () => {
    await render(true);
    expect(caption()).toBe('打開 App，CEO 開場');
    expect(dots().map((dot) => dot.getAttribute('aria-label'))).toEqual(['selfTestStep:1', 'selfTestStep:2', 'selfTestStep:3']);
    expect(dots()[0].getAttribute('aria-current')).toBe('step');
    expect(q('media-viewer-counter')).toBeNull();
    expect(q('media-viewer-video')).toBeNull();

    await act(async () => dots()[2].click());
    expect(caption()).toBe('出套用範本卡');
    expect(dots()[2].getAttribute('aria-current')).toBe('step');
    await act(async () => { window.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowLeft' })); });
    expect(caption()).toBe('CEO 問事業怎麼做');
    // No next recording to move to: going left from the first image stays on the first image
    await act(async () => dots()[0].click());
    await act(async () => { window.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowLeft' })); });
    expect(caption()).toBe('打開 App，CEO 開場');
  });

  it('fits the picture into the screen and draws its green boxes on it', async () => {
    await render(true, key(2));
    await act(async () => {});
    const frame = await loadImage(390, 844, { w: 375, h: 600 });
    expect(frame.style.width).toBe(`${390 * (600 / 844)}px`);
    expect(frame.style.height).toBe('600px');
    const looks = [...frame.querySelectorAll<HTMLElement>('[data-testid="media-viewer-look"]')];
    expect(looks).toHaveLength(1);
    expect([looks[0].style.left, looks[0].style.top, looks[0].style.width]).toEqual(['10%', '50%', '50%']);
  });

  it('keeps the title at the top and puts the step description under the picture', async () => {
    await render(true);
    expect(caption()).toBe('打開 App，CEO 開場');
    const detail = q('media-viewer-detail')!;
    expect([...detail.querySelectorAll('p')].map((p) => p.textContent)).toEqual(['每一格右上角是負責人頭像。', '打開發文員的對話，不會自動送出。']);
    expect(detail.closest('.psbx-media-viewer-header')).toBeNull();
    expect(detail.compareDocumentPosition(q('media-viewer-stage')!) & Node.DOCUMENT_POSITION_PRECEDING).toBeTruthy();
    // A step without a description has only the page dots under the image
    await act(async () => dots()[1].click());
    expect(q('media-viewer-detail')).toBeNull();
  });

  it('puts report here at the top right, pressable once the picture is shown', async () => {
    frame.ready = true;
    await render(true);
    const report = q('media-report') as HTMLButtonElement;
    expect(report.closest('.psbx-media-viewer-header')).not.toBeNull();
    expect(report.nextElementSibling).toBe(q('media-viewer-close'));
    expect(report.disabled).toBe(true);
    await loadImage(390, 844, { w: 375, h: 600 });
    expect(report.disabled).toBe(false);
  });

  it('keeps the whole box: recording and pictures, counted, when opened from anywhere else', async () => {
    await render(false, key(0));
    expect(q('media-viewer-counter')?.textContent).toBe('mediaCounter:1/4');
    expect(q('media-viewer-dots')).toBeNull();
  });
});
