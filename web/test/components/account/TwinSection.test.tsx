// @vitest-environment jsdom
// The review twin in settings: one switch (all boxes) that saves on tap and reverts if saving fails; the rules it learned, one per line, tap to see the original words and source, and delete.
import { act, createElement } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { I18nextProvider } from '../../../src/i18n/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { TwinSection } from '../../../src/components/account/TwinSection';
import { i18n } from '../../../src/i18n/config';

const rule = { id: 'rule_1', text: '多出來的東西一律拿掉', sources: [{ kind: 'reply', where: 'acme', quote: '這個不需要，拿掉', at: '2026-12-20T10:00:00Z' }, { kind: 'rule', where: 'CLAUDE.md', quote: '嚴禁兩份' }] };
const fake = vi.hoisted(() => ({
  twinSettings: vi.fn(),
  setTwin: vi.fn(),
  deleteTwinRule: vi.fn(),
}));
vi.mock('../../../src/api/client', async (importOriginal) => ({
  ...(await importOriginal<object>()),
  api: { twinSettings: fake.twinSettings, setTwin: fake.setTwin, deleteTwinRule: fake.deleteTwinRule },
}));

let root: Root;
let container: HTMLDivElement;
beforeEach(async () => {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  await i18n.changeLanguage('zh-Hant');
  fake.twinSettings.mockResolvedValue({ on: true, rules: [rule] });
  fake.setTwin.mockImplementation(async (_t: string, on: boolean) => ({ on, rules: [rule] }));
  fake.deleteTwinRule.mockResolvedValue({ on: true, rules: [] });
  container = document.createElement('div');
  document.body.append(container);
  root = createRoot(container);
  await act(async () => root.render(createElement(I18nextProvider, { i18n }, createElement(TwinSection, { token: 'member-token', surface: 'shell' }))));
  await act(async () => {});
});
afterEach(async () => {
  await act(async () => root.unmount());
  container.remove();
  vi.unstubAllGlobals();
  for (const fn of Object.values(fake)) fn.mockReset();
});

const q = (testId: string) => container.querySelector<HTMLElement>(`[data-testid="${testId}"]`);

describe('review twin settings', () => {
  it('is one switch for every box, saved as soon as it is flipped', async () => {
    expect(q('twin-section')?.textContent).toContain('驗收分身');
    expect(q('twin-section')?.textContent).not.toMatch(/\d+ ?點/);
    expect(q('twin-switch')?.getAttribute('aria-checked')).toBe('true');
    await act(async () => q('twin-switch')!.click());
    expect(fake.setTwin).toHaveBeenCalledWith('member-token', false);
    expect(q('twin-switch')?.getAttribute('aria-checked')).toBe('false');
    fake.setTwin.mockRejectedValueOnce(new Error('offline'));
    await act(async () => q('twin-switch')!.click());
    expect(q('twin-switch')?.getAttribute('aria-checked')).toBe('false');
  });

  it('lists what it learned, shows the words behind a rule and deletes it', async () => {
    expect(q('twin-open-rules')?.textContent).toContain('它學到的 1 條');
    await act(async () => q('twin-open-rules')!.click());
    const item = q('twin-rule')!;
    expect(item.textContent).toContain('多出來的東西一律拿掉');
    expect(item.textContent).toContain('acme 的對話');
    await act(async () => item.querySelector('button')!.click());
    expect(item.textContent).toContain('「這個不需要，拿掉」');
    expect(item.textContent).toContain('CLAUDE.md');
    await act(async () => q('twin-rule-delete')!.click());
    expect(fake.deleteTwinRule).toHaveBeenCalledWith('member-token', 'rule_1');
    expect(q('twin-rule')).toBeNull();
    await act(async () => q('twin-rules-back')!.click());
    expect(q('twin-open-rules')?.textContent).toContain('它學到的 0 條');
  });
});
