import { useTranslation } from 'react-i18next';
import type { i18n as I18n } from 'i18next';
import { reviewHost } from './host';
import en from './locales/en.json';
import zhHant from './locales/zh-Hant.json';
import ja from './locales/ja.json';
import ko from './locales/ko.json';
import vi from './locales/vi.json';

// The recording bar, drawing and laser strings live in their own namespace ("review") on the host
// app's i18next instance, so they follow the app's language. Components always name that instance
// instead of reading the surrounding Provider: pages may run their own instance.
const NS = 'review';
const loaded = new WeakSet<I18n>();

function reviewI18n(): I18n {
  const i18n = reviewHost().i18n!;
  if (!loaded.has(i18n)) {
    for (const [lng, res] of [['en', en], ['zh-Hant', zhHant], ['zh-TW', zhHant], ['zh', zhHant], ['ja', ja], ['ko', ko], ['vi', vi]] as const) {
      // Keys the app already put in this namespace stay as they are
      i18n.addResourceBundle(lng, NS, res, true, false);
    }
    loaded.add(i18n);
  }
  return i18n;
}

export function useReviewTranslation() {
  return useTranslation(NS, { i18n: reviewI18n() });
}

export function reviewT(key: string, options?: Record<string, unknown>): string {
  return reviewI18n().t(key, { ns: NS, ...options });
}
