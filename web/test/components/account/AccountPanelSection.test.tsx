// @vitest-environment jsdom
// The section placed in the shell's account page: the account page may open before ParallelPreview's home, when ParallelPreview hasn't picked up the sign-in state yet.
// The section connects on its own and draws nothing until connected (billing calling the API with an empty token would count as signed out and sign out on the 401).
import { act, createElement } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AccountPanelSection } from '../../../src/components/account/AccountPanelSection';
import { useAuthStore } from '../../../src/stores/authStore';

let root: Root;
let container: HTMLDivElement;
const seen: string[] = [];
const body = (token: string) => { seen.push(token); return createElement('span', { 'data-testid': 'inner' }, token); };

beforeEach(() => {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  useAuthStore.getState().clear();
  seen.length = 0;
  container = document.createElement('div');
  document.body.append(container);
  root = createRoot(container);
});
afterEach(async () => {
  await act(async () => root.unmount());
  container.remove();
  vi.unstubAllGlobals();
  localStorage.clear();
});

describe('section in the shell account panel', () => {
  it('picks up the signed-in member before drawing, never with an empty token', async () => {
    localStorage.setItem('accessToken', 'member-token');
    await act(async () => root.render(createElement(AccountPanelSection, { testId: 'section' }, body)));
    expect(container.querySelector('[data-testid="inner"]')?.textContent).toBe('member-token');
    expect(seen).not.toContain('');
    expect(useAuthStore.getState().session?.token).toBe('member-token');
  });

  it('stays empty when nobody is signed in', async () => {
    await act(async () => root.render(createElement(AccountPanelSection, { testId: 'section' }, body)));
    expect(container.querySelector('[data-testid="section"]')).not.toBeNull();
    expect(container.querySelector('[data-testid="inner"]')).toBeNull();
    expect(seen).toEqual([]);
  });
});
