import { afterEach, describe, expect, it, vi } from 'vitest';

// Language of the takeover page (/box/<id>?t=…&lang=…): a browser that never picked a language follows the URL's lang (the account language),
// a language picked in the app wins, and without lang in the URL it follows the browser.
function fakeBrowser(search: string, stored: string | null, browserLang = 'en-US') {
  const store = new Map<string, string>(stored ? [['i18nextLng', stored]] : []);
  const localStorage = {
    getItem: (k: string) => store.get(k) ?? null,
    setItem: (k: string, v: string) => void store.set(k, String(v)),
    removeItem: (k: string) => void store.delete(k),
  };
  vi.stubGlobal('window', { location: { search, hash: '', pathname: '/box/b1' }, localStorage });
  vi.stubGlobal('localStorage', localStorage);
  vi.stubGlobal('navigator', { language: browserLang, languages: [browserLang] });
}

// Language detection is the shell's (the address, what this browser picked, the browser's language);
// the screens' instance follows it. Load the shell first, as the app does.
async function detected(): Promise<string> {
  vi.resetModules();
  await import('../../app/shell');
  const { i18n } = await import('../../src/i18n/config');
  if (!i18n.isInitialized) await new Promise((resolve) => i18n.on('initialized', resolve));
  return i18n.language;
}

afterEach(() => {
  vi.unstubAllGlobals();
  vi.resetModules();
});

describe('i18n language detection', () => {
  it('follows the lang of a takeover link over an English browser', async () => {
    fakeBrowser('?t=v1.box.1.n.sig&lang=zh-Hant', null);
    expect(await detected()).toBe('zh-Hant');
  });

  it('keeps the language the person chose in the app', async () => {
    fakeBrowser('?t=v1.box.1.n.sig&lang=zh-Hant', 'ja');
    expect(await detected()).toBe('ja');
  });

  it('follows the browser when the link has no lang', async () => {
    fakeBrowser('?t=v1.box.1.n.sig', null, 'ja-JP');
    expect(await detected()).toBe('ja');
  });
});

describe('the app\'s own wording', () => {
  it('lays Shell.messages over the screens\' strings and keeps the rest', async () => {
    fakeBrowser('', 'zh-Hant');
    vi.resetModules();
    const { standaloneShell } = await import('../../app/shell');
    const { configureShell } = await import('../../src/shell');
    configureShell({ ...standaloneShell, messages: { 'zh-Hant': { boxBackToOrigin: '回到筆記' } } });
    const { i18n } = await import('../../src/i18n/config');
    if (!i18n.isInitialized) await new Promise((resolve) => i18n.on('initialized', resolve));
    await i18n.changeLanguage('zh-Hant');
    expect(i18n.t('boxBackToOrigin')).toBe('回到筆記');
    expect(i18n.t('testerClaimLogin')).toBe('登入領點數');
    await i18n.changeLanguage('en');
    expect(i18n.t('boxBackToOrigin')).toBe('Back to the conversation');
  });
});
