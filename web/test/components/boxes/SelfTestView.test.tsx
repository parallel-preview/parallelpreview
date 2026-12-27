// @vitest-environment jsdom
// The self-test in the AI section of the box page, laid out like the handover long image: at the top, what was tested and how it was recorded;
// below, one row per step with the screenshot on the left (green boxes mark where to look) and "Step N", a bold title and the explanation on the right.
// No video; tapping a screenshot hands the whole set to the outer enlarged viewer. Without recorded steps there is only a title and one line of explanation.
import { act, createElement } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { SelfTest } from '../../../src/lib/selfTest';

vi.mock('../../../src/i18n/react', async (importOriginal) => ({ ...(await importOriginal<object>()), useTranslation: () => ({ t: (key: string, o?: { n?: number }) => (o?.n ? `${key}:${o.n}` : key), i18n: { language: 'en' } }) }));

let root: Root;
let container: HTMLDivElement;
beforeEach(() => {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  container = document.createElement('div');
  document.body.append(container);
  root = createRoot(container);
});
afterEach(async () => {
  await act(async () => root.unmount());
  container.remove();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

const test3: SelfTest = {
  key: 'e1', at: '2026-12-10T08:00:00Z', title: '套用範本：新帳號從開場走到開始', setup: 'dev 新測試帳號，手機 390×844，網頁殼 1.10.4500',
  steps: [
    { title: '打開 App，CEO 開場', text: ['新帳號第一次打開，CEO 問想自動化哪個領域。', '選「經營事業」，按「送出答覆」。'], image: 'https://s3.test/0.jpg', looks: [{ x: 0.5154, y: 0.2595, w: 0.1974, h: 0.0355 }, { x: 0.6974, y: 0.4123, w: 0.2103, h: 0.0403 }], width: 780, height: 1688, index: 1 },
    { title: '按「開始」（20 秒後）', text: ['卡片右上變「已開始」，不能再改。'], image: 'https://s3.test/1.jpg', looks: [], index: 2 },
    { title: '回訂單列表', text: [], image: 'https://s3.test/2.jpg', looks: [], index: 3 },
  ],
};

async function render(test: SelfTest, onOpenStep = vi.fn()) {
  const { SelfTestView } = await import('../../../src/components/boxes/SelfTestView');
  await act(async () => root.render(createElement(SelfTestView, { test, onOpenStep })));
  return onOpenStep;
}
const rows = () => [...container.querySelectorAll<HTMLLIElement>('[data-testid="self-test-step"]')];
const shot = (row: HTMLElement) => row.querySelector<HTMLButtonElement>('[data-testid="self-test-shot"]')!;

describe('SelfTestView', () => {
  it('puts the title and how it was tested on top, then one row per step: picture left, step number, title and text right', async () => {
    await render(test3);
    expect(container.querySelector('h3')?.textContent).toBe('套用範本：新帳號從開場走到開始');
    expect(container.querySelector('[data-testid="self-test-setup"]')?.textContent).toBe('dev 新測試帳號，手機 390×844，網頁殼 1.10.4500selfTestLookHint');
    expect(rows()).toHaveLength(3);
    const [first] = rows();
    expect(first.className).toContain('grid-cols-[minmax(0,5fr)_minmax(0,7fr)]');
    expect(first.firstElementChild).toBe(shot(first));
    expect(shot(first).querySelector('img')?.getAttribute('src')).toBe('https://s3.test/0.jpg');
    expect(shot(first).querySelector('img')?.style.aspectRatio).toBe('780 / 1688');
    const words = first.lastElementChild!;
    expect([...words.children].map((el) => el.textContent)).toEqual(['selfTestStep:1', '打開 App，CEO 開場', '新帳號第一次打開，CEO 問想自動化哪個領域。', '選「經營事業」，按「送出答覆」。']);
    expect(words.querySelector('h4')?.textContent).toBe('打開 App，CEO 開場');
    expect(rows()[2].lastElementChild!.children).toHaveLength(2);
    expect(container.querySelector('video')).toBeNull();
  });

  it('draws each look as a green box over the picture, in shares of its size', async () => {
    await render(test3);
    const looks = [...shot(rows()[0]).querySelectorAll<HTMLSpanElement>('[data-testid="self-test-look"]')];
    expect(looks).toHaveLength(2);
    expect(looks[0].style.left).toBe('51.54%');
    expect(looks[0].style.width).toBe('19.74%');
    expect(looks[0].style.borderColor).toBe('rgb(22, 163, 74)');
    expect(shot(rows()[1]).querySelectorAll('[data-testid="self-test-look"]')).toHaveLength(0);
  });

  it('opens the tapped picture, for the viewer to show the whole set from there', async () => {
    const open = await render(test3);
    expect(shot(rows()[1]).getAttribute('aria-label')).toBe('selfTestOpenStep:2');
    await act(async () => shot(rows()[1]).click());
    expect(open).toHaveBeenCalledWith(test3.steps[1]);
  });

  it('says what the green boxes are only when a step has one', async () => {
    await render({ ...test3, setup: '', steps: test3.steps.slice(1) });
    expect(container.querySelector('[data-testid="self-test-setup"]')).toBeNull();
    await render({ ...test3, setup: '' });
    expect(container.querySelector('[data-testid="self-test-setup"]')?.textContent).toBe('selfTestLookHint');
  });

  it('says so when the recording has no steps, and uses a plain title when the AI wrote none', async () => {
    await render({ ...test3, title: '', setup: '', steps: [] });
    expect(container.querySelector('h3')?.textContent).toBe('selfTestTitle');
    expect(container.querySelector('[data-testid="self-test-setup"]')).toBeNull();
    expect(container.textContent).toContain('selfTestNoSteps');
    expect(rows()).toHaveLength(0);
  });
});
