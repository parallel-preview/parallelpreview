// @vitest-environment jsdom
// Taking over a box that is not awake yet: the sentence in the middle of the screen says what is really happening to it (control's waking message), with the seconds that step has waited.
import { act, createElement } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { WakeProgress } from '../../../src/api/types';
import { TakeoverWaiting } from '../../../src/components/takeover/TakeoverParts';
import { wakingPhase } from '../../../src/lib/useTakeoverSession';
import en from '../../../src/locales/en.json';

vi.mock('../../../src/i18n/react', async (importOriginal) => ({ ...(await importOriginal<object>()), useTranslation: () => ({ t: (key: string) => key }) }));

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

describe('waiting for a box to wake, on the takeover screen', () => {
  const cases: [string, Pick<WakeProgress, 'phase' | 'doing'>, string][] = [
    ['still going to sleep', { phase: 'box', doing: 'freezing' }, 'boxFreezing'],
    ['resuming where it was', { phase: 'box', doing: 'thawing' }, 'takeoverPhaseWaking'],
    ['moving to another host', { phase: 'box', doing: 'moving' }, 'boxMoving'],
    ['coming back from its archive', { phase: 'box', doing: 'restoring' }, 'boxRestoringArchived'],
    ['a server that does not say', { phase: 'box' }, 'takeoverPhaseWaking'],
    ['something this version has no text for', { phase: 'box', doing: 'polishing' as WakeProgress['doing'] }, 'takeoverPhaseWaking'],
    ['awake, its phone still coming back', { phase: 'phone', doing: 'moving' }, 'boxWakingPhoneIos'],
  ];
  it.each(cases)('%s', async (_, message, key) => {
    await act(async () => root.render(createElement(TakeoverWaiting, { phase: wakingPhase(message), since: Date.now() })));
    expect(container.querySelector('[data-testid="takeover-phase"]')!.textContent).toBe(`${key}elapsedSeconds`);
    expect(en).toHaveProperty(key);
  });
});
