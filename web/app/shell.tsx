// The standalone app's shell. Imported first by every entry (main.tsx, the MCP page): it hands the screens
// plain components, a fetch that signs requests with the API key on this device, @parallelpreview/review with its
// built-in defaults, and speech to text when the server has it.
import { useSyncExternalStore } from 'react';
import i18next from 'i18next';
import { I18nextProvider, useTranslation } from 'react-i18next';
import * as review from '@parallelpreview/review';
import { Button, Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle, Input, cn } from '@parallelpreview/review/ui';
import { configureShell, type Shell, type PlatformRequestOptions, type PlatformResponse } from '../src/shell';
import { Checkbox, NativeSelect, Switch, Tabs, TabsContent, TabsList, TabsTrigger, Textarea, ToggleGroup, ToggleGroupItem } from '../src/shell/plain';
import { speechVoice } from '../src/shell/dictation';
import { idleVoice } from '../src/shell/idleVoice';
import { reviewSpeech } from '../src/shell/speech';
import { iconRegistry } from './icons';
import { readToken, subscribeToken } from './session';

declare const __PP_VERSION__: string;

/** Where the server is: same origin by default; VITE_PP_API_ORIGIN points a dev server elsewhere. */
const apiOrigin = (import.meta.env.VITE_PP_API_ORIGIN as string | undefined)?.replace(/\/+$/, '') || '';
/** What the server says about itself in the page (appPages in cmd/parallelpreview): whether it turns speech into text (VITE_PP_SPEECH=1 on a dev server), and the sign of its money. */
const mark = (name: string): string => (typeof document !== 'undefined' && document.querySelector?.(`meta[name="parallelpreview-${name}"]`)?.getAttribute('content')) || '';
const hasSpeech = import.meta.env.VITE_PP_SPEECH === '1' || !!mark('speech');
const appOrigin = typeof location !== 'undefined' ? location.origin : '';

async function platformRequest<T>(options: PlatformRequestOptions): Promise<PlatformResponse<T>> {
  const url = /^https?:\/\//.test(options.url) ? options.url : `${apiOrigin}${options.url}`;
  const token = options.anonymous ? '' : readToken();
  const headers: Record<string, string> = { ...(options.headers || {}) };
  if (token && !headers.Authorization) headers.Authorization = `Bearer ${token}`;
  let body: BodyInit | undefined;
  if (options.form) body = options.form;
  else if (options.body !== undefined) {
    body = typeof options.body === 'string' ? options.body : JSON.stringify(options.body);
    if (!headers['Content-Type']) headers['Content-Type'] = 'application/json';
  }
  const response = await fetch(url, { method: options.method || 'GET', headers, body, signal: options.signal });
  const text = await response.text();
  let data: unknown = text;
  try { data = text ? JSON.parse(text) : null; } catch { /* not JSON: hand back the text */ }
  return { ok: response.ok, status: response.status, data: data as T };
}

function useIsSignedIn(): boolean {
  return useSyncExternalStore(subscribeToken, () => !!readToken(), () => false);
}

/** The theme picked in Settings (the same key the screens' theme switch writes), or the system's. */
function applyPreferredThemeToRoot(): void {
  let mode = 'system';
  try { mode = localStorage.getItem('psbx.themeMode') || 'system'; } catch { /* default */ }
  const dark = mode === 'dark' || (mode === 'system' && !!window.matchMedia?.('(prefers-color-scheme: dark)').matches);
  document.documentElement.classList.toggle('theme-dark', dark);
  document.documentElement.classList.toggle('theme-light', !dark);
}

function loginUrl(next?: string): string {
  return `/sign-in${next ? `?next=${encodeURIComponent(next)}` : ''}`;
}

// The app's language (the screens' translations follow the default i18next instance): the one picked in
// the app before, then ?lang= on the address (links carry the account's language), then the browser's.
function detectLanguage(): string {
  let chosen: string | null = null;
  try { chosen = localStorage.getItem('i18nextLng'); } catch { /* storage unavailable */ }
  const search = typeof window !== 'undefined' ? window.location?.search || '' : '';
  const lang = chosen || new URLSearchParams(search).get('lang') || (typeof navigator !== 'undefined' ? navigator.language : '') || 'en';
  return lang.toLowerCase().startsWith('zh') ? 'zh-Hant' : lang.split(/[-_]/)[0];
}
if (i18next.isInitialized) void i18next.changeLanguage(detectLanguage());
else void i18next.init({ lng: detectLanguage(), resources: {}, fallbackLng: 'en', interpolation: { escapeValue: false } });

// The audio goes from the person's own server to the service they set a key for, not to ParallelPreview.
const speechMessages: Shell['messages'] = {
  en: { voiceConsentTitle: 'Voice input', voiceConsentBody: "Your audio goes to your own server, and from there to the speech service set up on it (OpenAI unless you changed it), which turns it into text. It never goes to ParallelPreview's cloud. You can always type instead." },
  'zh-Hant': { voiceConsentTitle: '語音輸入', voiceConsentBody: '你的聲音會送到你自己的伺服器，再送到上面設定的語音服務轉成文字（沒改的話是 OpenAI）。不會送到平行驗收的雲端，也可以改用打字。' },
  ja: { voiceConsentTitle: '音声入力', voiceConsentBody: '音声はあなた自身のサーバーに送られ、そこに設定された音声サービス（変更していなければ OpenAI）で文字に変換されます。ParallelPreview のクラウドには送られません。文字入力もいつでも使えます。' },
  ko: { voiceConsentTitle: '음성 입력', voiceConsentBody: '음성은 내 서버로 전송되고, 서버에 설정된 음성 서비스(바꾸지 않았다면 OpenAI)가 텍스트로 변환합니다. ParallelPreview 클라우드로는 전송되지 않습니다. 언제든 직접 입력할 수도 있습니다.' },
  vi: { voiceConsentTitle: 'Nhập bằng giọng nói', voiceConsentBody: 'Âm thanh được gửi đến máy chủ của chính bạn, rồi đến dịch vụ giọng nói đã cài trên đó (OpenAI nếu bạn không đổi) để chuyển thành văn bản. Âm thanh không được gửi đến đám mây của ParallelPreview. Bạn luôn có thể gõ thay vì nói.' },
};
if (hasSpeech) review.configureReviewHost({ voice: reviewSpeech });

export const standaloneShell: Shell = {
  i18next,
  reactI18next: { useTranslation, I18nextProvider },
  config: {
    apiOrigin,
    appOrigin,
    appHosts: [typeof location !== 'undefined' ? location.host.toLowerCase() : 'localhost'],
    environment: (import.meta.env.MODE as string) || 'production',
    // Points are held by the hosted service's accounts
    rewards: ['none', 'cash'],
    cashSign: mark('cash') || '$',
  },
  Button, Checkbox, Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle, Input, NativeSelect, Switch,
  Tabs, TabsContent, TabsList, TabsTrigger, Textarea, ToggleGroup, ToggleGroupItem,
  iconRegistry,
  cn,
  getAppInfo: () => ({ version: typeof __PP_VERSION__ === 'string' ? __PP_VERSION__ : '', runtime: 'web' }),
  platformRequest,
  openExternalUrl: async (url) => { window.open(url, '_blank', 'noopener'); return true; },
  saveBlobToDisk: async (blob, fileName) => {
    const href = URL.createObjectURL(blob);
    const a = document.createElement('a');
    a.href = href; a.download = fileName; a.click();
    setTimeout(() => URL.revokeObjectURL(href), 10_000);
    return true;
  },
  hideFloatingButtons: () => () => {},
  pageHistoryBack: () => history.back(),
  requireLogin: async () => {
    if (readToken()) return true;
    location.assign(loginUrl(location.pathname + location.search));
    return false;
  },
  useIsSignedIn,
  usePublicPageRoute: () => ({ path: '', lang: '' }),
  setPublicPageHead: (head) => { if (head.title) document.title = head.title; },
  applyPreferredThemeToRoot,
  loginUrl,
  APP_BASE: '/',
  publicSitePageReturnPath: () => location.pathname + location.search,
  voice: hasSpeech ? speechVoice : idleVoice,
  messages: speechMessages,
  review,
};

configureShell(standaloneShell);
