// @vitest-environment jsdom
// Two typing buttons on a phone: Paste sends the text in this device's clipboard into the box (e.g. an access token),
// and when the clipboard can't be read it brings up this device's keyboard instead; both are disabled until connected; after a long press on the screen the Paste button lights up as a hint.
import { act, createElement } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { TakeoverControls } from '../../../src/components/takeover/useTakeoverControls';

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

function controls(pasted: boolean, interactive = true, pasteHint = false) {
  const stage = { pasteFromDevice: vi.fn(async () => pasted), setSoftKeyboard: vi.fn(), softKeyboardOpen: false, focus: vi.fn(), toggleSoftKeyboard: vi.fn() };
  const c = { interactive, softKeyboard: false, pasteHint, stageRef: { current: stage } } as unknown as TakeoverControls;
  return { c, stage };
}

async function render(c: TakeoverControls) {
  const { ScreenInputButtons } = await import('../../../src/components/takeover/TakeoverParts');
  await act(async () => root.render(createElement(ScreenInputButtons, { c, large: true })));
  return container.querySelector<HTMLButtonElement>('[data-testid="paste-button"]')!;
}

describe('screen input buttons', () => {
  it('pastes the device clipboard into the box', async () => {
    const { c, stage } = controls(true);
    const paste = await render(c);
    expect(paste.textContent).toContain('takeoverPaste');
    await act(async () => { paste.click(); await Promise.resolve(); });
    expect(stage.pasteFromDevice).toHaveBeenCalledOnce();
    expect(stage.setSoftKeyboard).not.toHaveBeenCalled();
  });

  it("opens this device's keyboard when the clipboard cannot be read", async () => {
    const { c, stage } = controls(false);
    const paste = await render(c);
    await act(async () => { paste.click(); await Promise.resolve(); });
    expect(stage.setSoftKeyboard).toHaveBeenCalledWith(true);
  });

  it('stays disabled until the screen is connected', async () => {
    const { c } = controls(true, false);
    const paste = await render(c);
    expect(paste.disabled).toBe(true);
    expect(container.querySelector<HTMLButtonElement>('[data-testid="keyboard-toggle"]')!.disabled).toBe(true);
  });
});
