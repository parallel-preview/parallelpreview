import { useEffect, useRef, useState, type FormEvent } from 'react';
import { I18nextProvider, useTranslation } from '../src/i18n/react';
import { Button, Input, iconRegistry } from '../src/shell';
import { i18n } from '../src/i18n/config';
import { api } from '../src/api/client';
import { BoxesPage } from '../src/pages/BoxesPage';
import { BoxTakeoverPage } from '../src/pages/BoxTakeoverPage';
import { DesignPage } from '../src/pages/DesignPage';
import { OAuthConsentPage } from '../src/pages/OAuthConsentPage';
import { SubPage } from '../src/components/common/SubPage';
import { ScreenPreference } from '../src/components/account/ScreenPreference';
import { SecretsSection } from '../src/components/account/SecretsSection';
import { TwinSection } from '../src/components/account/TwinSection';
import { useAuthStore, updateMemberSession } from '../src/stores/authStore';
import { useTakeoverStore } from '../src/stores/takeoverStore';
import { useAccountLanguage } from '../src/lib/useAccountLanguage';
import { navigate, useRoute, type Route } from '../src/lib/router';
import { useIsCompactLayout, useSystemThemeFollow } from '../src/lib/layout';
import Logo from '../src/assets/logo_mark.svg?react';
import { readToken, subscribeToken, writeToken } from './session';
import '../src/product.css';

type DetailRoute = Extract<Route, { name: 'box' | 'design' }>;

/** Whether the server takes this browser's requests (the list of boxes is the cheapest thing to ask). */
async function signedIn(token: string): Promise<boolean> {
  try {
    await api.listBoxes(token);
    return true;
  } catch (e) {
    if ((e as { status?: number }).status === 401) return false;
    throw e;
  }
}

export function App() {
  const [token, setToken] = useState(readToken);
  useEffect(() => subscribeToken(() => setToken(readToken())), []);
  useSystemThemeFollow();
  return <I18nextProvider i18n={i18n}>{token ? <Workspace token={token} /> : <SignIn />}</I18nextProvider>;
}

/** Signed out: paste this server's API key. */
function SignIn() {
  const { t } = useTranslation();
  const [key, setKey] = useState('');
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);
  const submit = async (event: FormEvent) => {
    event.preventDefault();
    const value = key.trim();
    if (!value) return;
    setBusy(true);
    setError('');
    writeToken(value);
    try {
      if (!await signedIn(value)) throw Object.assign(new Error('refused'), { status: 401 });
      const next = new URLSearchParams(location.search).get('next');
      if (next?.startsWith('/') && !next.startsWith('//')) navigate(next, { replace: true });
      else if (location.pathname === '/sign-in') navigate('/', { replace: true });
    } catch (e) {
      writeToken('');
      setError((e as { status?: number }).status === 401 ? t('signInKeyRefused') : t('authErrorNetwork'));
    } finally {
      setBusy(false);
    }
  };
  return <main className="flex min-h-dvh items-center justify-center bg-background p-6 text-foreground" data-testid="sign-in">
    <form className="flex w-full max-w-sm flex-col gap-4" onSubmit={submit}>
      <div className="flex items-center gap-2 text-[15px] font-semibold"><Logo className="size-6" />{t('appName')}</div>
      <h1 className="text-xl font-semibold">{t('signInKeyTitle')}</h1>
      <p className="text-sm text-muted-foreground">{t('signInKeyDescription')}</p>
      <label className="flex flex-col gap-1.5 text-sm font-medium">
        {t('signInKeyLabel')}
        <Input type="password" autoComplete="off" value={key} onChange={(e: { target: HTMLInputElement }) => setKey(e.target.value)} data-testid="sign-in-key" />
      </label>
      {error && <p role="alert" className="text-sm text-destructive-text">{error}</p>}
      <Button type="submit" disabled={busy || !key.trim()} data-testid="sign-in-submit">{t('signInKeySubmit')}</Button>
    </form>
  </main>;
}

function Workspace({ token }: { token: string }) {
  const { t } = useTranslation();
  const route = useRoute();
  const compact = useIsCompactLayout();
  const session = useAuthStore((s) => s.session);
  const [error, setError] = useState('');
  useAccountLanguage(session?.token);
  useEffect(() => {
    let cancelled = false;
    updateMemberSession();
    signedIn(token).then((ok) => {
      if (!cancelled && !ok) writeToken('');
    }).catch(() => {
      if (!cancelled) setError(t('authErrorNetwork'));
    });
    return () => { cancelled = true; useTakeoverStore.getState().disconnect(); };
  }, [token]); // eslint-disable-line react-hooks/exhaustive-deps
  useEffect(() => {
    if (session?.token) useTakeoverStore.getState().connect(session.token);
  }, [session?.token]);

  const last = useRef<DetailRoute | null>(null);
  if (route.name === 'box' || route.name === 'design') last.current = route;
  const detail = route.name === 'box' || route.name === 'design' ? route : null;
  if (route.name === 'account') {
    return <SubPage onBack={() => navigate('/')} testId="settings-subpage">
      {session && <div className="mx-auto flex w-full max-w-xl flex-col gap-6 overflow-y-auto p-4">
        <ScreenPreference token={session.token} />
        <TwinSection token={session.token} />
        <SecretsSection token={session.token} />
        <Button variant="outline" onClick={() => { writeToken(''); updateMemberSession(); navigate('/'); }} data-testid="sign-out">{t('logout')}</Button>
      </div>}
    </SubPage>;
  }
  return <div className="flex h-dvh min-h-0 w-full bg-background text-foreground">
    <div className={`flex min-h-0 min-w-0 flex-col ${detail && compact ? 'hidden' : 'flex-1'} ${detail && !compact ? 'max-w-md border-r' : ''}`}>
      <Header />
      {error && <div role="alert" className="px-4 py-3 text-destructive-text">{error}<Button variant="ghost" onClick={() => location.reload()}>{t('retry')}</Button></div>}
      <main className="min-h-0 flex-1">
        {route.name === 'oauth-consent' ? session && <OAuthConsentPage requestId={route.requestId} token={session.token} /> : <BoxesPage />}
      </main>
    </div>
    {detail && <div className="h-full min-w-0 flex-1 bg-background" data-testid="box-overlay">
      {detail.name === 'design'
        ? <DesignPage designId={detail.designId} />
        : <BoxTakeoverPage boxId={detail.boxId} token={detail.token} media={!!detail.media} view={detail.view} tester={detail.tester} />}
    </div>}
  </div>;
}

const SettingIcon = iconRegistry.settings;

function Header() {
  const { t } = useTranslation();
  return <header className="flex shrink-0 items-center gap-1 px-3 py-2">
    <button type="button" className="mr-auto flex min-w-0 items-center gap-2 rounded-[6px] px-1 py-1 text-[14px] font-semibold" onClick={() => navigate('/')} aria-label={t('appName')} data-testid="nav-home">
      <Logo className="size-5 shrink-0" /><span className="truncate">{t('appName')}</span>
    </button>
    <Button variant="ghost" size="icon" aria-label={t('settingsTitle')} onClick={() => navigate('/account')} data-testid="nav-settings">
      <SettingIcon className="size-5" />
    </Button>
  </header>;
}
