import { describe, expect, it, vi } from 'vitest';

vi.mock('../../src/api/client', () => ({ api: {} }));

import { syncAccountLanguage } from '../../src/lib/useAccountLanguage';
import type { AccountLanguage } from '../../src/api/types';

function fakeApi(saved: AccountLanguage) {
  const setLanguage = vi.fn(async (_token: string, language: Exclude<AccountLanguage, ''>) => ({ language }));
  const me = vi.fn(async () => ({ tenant: { id: 't1', github_login: '', language: saved } }));
  return { client: { me, setLanguage } as never, setLanguage };
}

describe('syncAccountLanguage', () => {
  it('saves the interface language when the account has none yet', async () => {
    const { client, setLanguage } = fakeApi('');
    expect(await syncAccountLanguage('tok', 'zh-Hant', client)).toBe(true);
    expect(setLanguage).toHaveBeenCalledWith('tok', 'zh-Hant');
  });

  it('saves the new language after the interface language changes', async () => {
    const { client, setLanguage } = fakeApi('zh-Hant');
    expect(await syncAccountLanguage('tok', 'en', client)).toBe(true);
    expect(setLanguage).toHaveBeenCalledWith('tok', 'en');
  });

  it('leaves the account alone when it already matches', async () => {
    const { client, setLanguage } = fakeApi('ja');
    expect(await syncAccountLanguage('tok', 'ja', client)).toBe(false);
    expect(setLanguage).not.toHaveBeenCalled();
  });
});
