// @vitest-environment jsdom
// The screen-only takeover page (?view=screen): a host app opens the takeover page inside its own cloud-computer sign-in screen,
// and draws the title and the "I'm signed in" button itself, so the takeover page draws no status bar or hand-back button and does not go fullscreen.
import { act, createElement } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

vi.mock('../../../src/i18n/react', async (importOriginal) => ({ ...(await importOriginal<object>()), useTranslation: () => ({ t: (key: string) => key }) }));
const enter = vi.fn();
vi.mock('../../../src/lib/useFullscreen', () => ({ useScreenFullscreen: () => ({ active: false, native: false, enter, toggle: vi.fn() }) }));
vi.mock('../../../src/lib/layout', () => ({ useIsCompactLayout: () => true }));
vi.mock('../../../src/lib/platform', async (importOriginal) => ({ ...(await importOriginal<object>()), hasTouch: true }));
vi.mock('../../../src/components/takeover/useTakeoverControls', () => ({
  useTakeoverControls: () => ({ session: { status: 'live', viewers: 0 } }),
}));
vi.mock('../../../src/components/takeover/TakeoverParts', () => ({
  STATUS_LABEL_KEYS: { live: 'takeoverStatusLive' },
  TAKEOVER_BAR_HEIGHT: 44,
  TakeoverBody: () => createElement('div', { 'data-testid': 'takeover-body' }),
  TakeoverActionButtons: () => createElement('button', { 'data-testid': 'return-button' }, 'return'),
  TakeoverFullscreenBar: () => null,
  TakeoverRequestText: () => null,
}));

let root: Root;
let container: HTMLDivElement;
beforeEach(() => {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  container = document.createElement('div');
  document.body.append(container);
  root = createRoot(container);
  enter.mockClear();
});
afterEach(async () => {
  await act(async () => root.unmount());
  container.remove();
  vi.unstubAllGlobals();
});

describe('takeover view', () => {
  it('screen only: just the box screen, no status bar, no hand-back button, no auto fullscreen', async () => {
    const { TakeoverView } = await import('../../../src/components/takeover/TakeoverView');
    await act(async () => root.render(createElement(TakeoverView, { boxId: 'box-1', token: 'tok', screenOnly: true })));
    expect(container.querySelector('[data-testid="takeover-body"]')).not.toBeNull();
    expect(container.querySelector('[data-view="screen"]')).not.toBeNull();
    expect(container.querySelector('[data-testid="return-button"]')).toBeNull();
    expect(container.querySelector('[data-testid="status-label"]')).toBeNull();
    expect(enter).not.toHaveBeenCalled();
  });

  it('full page on a phone: status bar with the hand-back button, enters fullscreen', async () => {
    const { TakeoverView } = await import('../../../src/components/takeover/TakeoverView');
    await act(async () => root.render(createElement(TakeoverView, { boxId: 'box-1', token: 'tok' })));
    expect(container.querySelector('[data-testid="return-button"]')).not.toBeNull();
    expect(container.querySelector('[data-testid="status-label"]')).not.toBeNull();
    expect(enter).toHaveBeenCalled();
  });
});
