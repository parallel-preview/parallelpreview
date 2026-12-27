import { shellConfig, shellI18next, shellMessages } from '../shell';
const i18n = shellI18next.createInstance();

import en from '../locales/en.json';
import zhHant from '../locales/zh-Hant.json';
import ja from '../locales/ja.json';
import ko from '../locales/ko.json';
import vi from '../locales/vi.json';

// The languages ParallelPreview supports are listed once, here: the list, how language codes are normalised,
// and the Intl locale for each. Adding a language only touches this block.
export const APP_LANGS = ['en', 'zh-Hant', 'ja', 'ko', 'vi'] as const;
export type AppLang = (typeof APP_LANGS)[number];

const MESSAGES: Record<AppLang, Record<string, string>> = { en, 'zh-Hant': zhHant, ja, ko, vi };
const INTL_LOCALES: Record<AppLang, string> = { en: 'en', 'zh-Hant': 'zh-TW', ja: 'ja', ko: 'ko-KR', vi: 'vi-VN' };

// zh, zh-TW, ko-KR, vi-VN, ja-JP… all map to a code in the list; anything else is en (missing strings fall back to en too)
export const resolveAppLang = (lng?: string): AppLang => {
  const l = (lng || '').toLowerCase();
  if (l.startsWith('zh')) return 'zh-Hant';
  return APP_LANGS.find((lang) => l === lang || l.startsWith(`${lang}-`) || l.startsWith(`${lang}_`)) ?? 'en';
};

// The app's own wording (Shell.messages) is laid over the screens' strings.
const translation = (lang: AppLang) => ({ ...MESSAGES[lang], ...shellMessages?.[lang] });
const resources = {
  ...Object.fromEntries(APP_LANGS.map((lang) => [lang, { translation: translation(lang) }])),
  'zh-TW': { translation: translation('zh-Hant') },
  zh: { translation: translation('zh-Hant') },
};

// Public pages that need no sign-in (takeover and handover links) have no plugin host, so the shell's language
// detection has not run. They decide in the shell's order: the language picked in the app (i18nextLng in
// localStorage), the URL's ?lang= (takeover links carry the account's language), then the browser's language.
export function publicPageLang(): AppLang {
  let chosen: string | null = null;
  try { chosen = localStorage.getItem('i18nextLng'); } catch { /* storage unavailable */ }
  return resolveAppLang(chosen || new URLSearchParams(window.location.search).get('lang') || navigator.language);
}

export function intlLocale(lng?: string): string {
  return INTL_LOCALES[resolveAppLang(lng)];
}

// The screens' own instance, following the app's language
void i18n.init({ resources, lng: shellI18next.language, fallbackLng:'en', interpolation:{escapeValue:false, defaultVariables:{ cash: shellConfig.cashSign }}, react:{useSuspense:false} });
shellI18next.on('languageChanged', (lang) => { void i18n.changeLanguage(lang); });
export { i18n };
