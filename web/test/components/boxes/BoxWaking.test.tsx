// @vitest-environment jsdom
// The waking cell says what it's waiting for from the reason control returns when it has no room: hosts being added (no_room, host_starting) says hosts are starting and it will wake even after leaving the page;
// no host can run this box (no_capable_host, e.g. it needs a fixed egress) says to wait for a host update; otherwise the normal waking message.
import { act, createElement } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { BoxAwake, WakeWait } from '../../../src/lib/boxWake';
import zhHant from '../../../src/locales/zh-Hant.json';
import en from '../../../src/locales/en.json';
import ja from '../../../src/locales/ja.json';

vi.mock('../../../src/i18n/react', async (importOriginal) => ({ ...(await importOriginal<object>()), useTranslation: () => ({ t: (key: string) => key, i18n: { language: 'en' } }) }));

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
});

const waiting = (wait: Partial<WakeWait>): BoxAwake => ({ wait: { since: Date.now(), phase: 'box', phone: '', host: '', ...wait }, error: '', retry: () => {} });
const shown = async (awake: BoxAwake) => {
  const { BoxWaking } = await import('../../../src/components/boxes/BoxWaking');
  await act(async () => root.render(createElement(BoxWaking, { awake, frozen: true })));
  return container.querySelector<HTMLElement>('[data-testid="box-waking"]')!;
};

describe('BoxWaking', () => {
  it('hosts being added: says another host is starting', async () => {
    const box = await shown(waiting({ host: 'adding' }));
    expect(box.textContent).toBe('reviewWakingHostAddingreviewWakingHostAddingElapsed');
    expect(box.dataset.host).toBe('adding');
  });

  it('no host can run the box: says so, even while restoring an archived box', async () => {
    const box = await shown(waiting({ host: 'none', restoring: true }));
    expect(box.textContent).toBe('reviewWakingNoHostreviewWakingNoHostDetail');
    expect(box.dataset.host).toBe('none');
  });

  it('room for the box: the plain waking text, no host state', async () => {
    const box = await shown(waiting({}));
    expect(box.textContent).toBe('reviewWakingBoxreviewWakingElapsed');
    expect(box.dataset.host).toBeUndefined();
  });

  it('every language has the texts, with the seconds waited while hosts are being added', () => {
    const keys = ['reviewWakingHostAdding', 'reviewWakingHostAddingElapsed', 'reviewWakingNoHost', 'reviewWakingNoHostDetail'];
    for (const locale of [zhHant, en, ja] as Record<string, string>[]) {
      for (const key of keys) expect(locale[key], key).toBeTruthy();
      expect(locale.reviewWakingHostAddingElapsed).toContain('{{seconds}}');
    }
  });
});
