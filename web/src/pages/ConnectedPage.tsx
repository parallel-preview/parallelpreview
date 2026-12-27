import { useEffect, useState } from 'react';
import { I18nextProvider, useTranslation } from '../i18n/react';
import { Button, iconRegistry } from '../shell';
import { applyPreferredThemeToRoot } from '../shell';
import { APP_BASE, loginUrl } from '../shell';
import { publicSitePageReturnPath } from '../shell';
import { apiRequest, isLoggedIn } from '../host/api';
import { i18n, publicPageLang } from '../i18n/config';
import { QrCode } from '../components/connected/QrCode';
import { IphoneSteps } from '../components/connected/IphoneSteps';
import {
  androidOpenUrl, cleanClientName, connectedDevice, handoffPageUrl, TESTFLIGHT_APP_URL, TESTFLIGHT_JOIN_URL, type ConnectedDevice,
} from '../lib/connectedLinks';
import '../product.css';

// ConnectedPage: the "Connected" page after connecting an AI (/connected?client=<AI tool name>).
// Reached when a local AI tool's adapter redirects the browser after exchanging its token, or in a new tab when a connection that needs "Allow" is approved (OAuthConsentPage).
// Requires sign-in (signed-out visitors sign in and come back here). Computers: QR codes on the right (one for Android, two for iPhone);
// Android phones: open the app directly or go to Google Play (with a one-time sign-in code, signed in automatically once installed); iPhone: download TestFlight first, then install; inside the app: go to the version list.
// While open, the one-time sign-in code is renewed every 10 minutes (codes expire after 15 minutes or one use); this browser page never redeems it.

const CODE_REFRESH_MS = 10 * 60_000;
const CheckIcon = iconRegistry['circle-check'] ?? (() => null);

applyPreferredThemeToRoot();
void i18n.changeLanguage(publicPageLang());

async function issueHandoffCode(): Promise<string | null> {
  const res = await apiRequest<{ code?: string }>({ url: '/membercenter/api/auth/login-handoff', method: 'POST', body: {} });
  return res.ok && typeof res.data?.code === 'string' ? res.data.code : null;
}

// Renew the code periodically: not while the page is in the background, and immediately on returning to foreground if the code is stale
function useHandoffCode(enabled: boolean): string | null {
  const [code, setCode] = useState<string | null>(null);
  useEffect(() => {
    if (!enabled) return;
    let cancelled = false;
    let issuedAt = 0;
    const refresh = () => {
      if (document.visibilityState === 'hidden') return;
      issuedAt = Date.now();
      issueHandoffCode().then((next) => { if (!cancelled && next) setCode(next); }).catch(() => { issuedAt = 0; });
    };
    const onVisible = () => { if (Date.now() - issuedAt >= CODE_REFRESH_MS) refresh(); };
    refresh();
    const timer = window.setInterval(onVisible, CODE_REFRESH_MS);
    document.addEventListener('visibilitychange', onVisible);
    return () => { cancelled = true; window.clearInterval(timer); document.removeEventListener('visibilitychange', onVisible); };
  }, [enabled]);
  return code;
}

export function ConnectedPage() {
  useEffect(() => { (window as { __hideBootOverlay?: () => void }).__hideBootOverlay?.(); }, []);
  return <I18nextProvider i18n={i18n}><Connected /></I18nextProvider>;
}

function Connected() {
  const { t } = useTranslation();
  const device: ConnectedDevice = connectedDevice(navigator, !!window.Capacitor?.isNativePlatform?.());
  const signedIn = isLoggedIn();
  const name = cleanClientName(new URLSearchParams(window.location.search).get('client')) || t('connectedSomeAI');
  const code = useHandoffCode(signedIn && (device === 'computer' || device === 'android'));
  // Version list: home on the same domain (each of the two app domains keeps its own sign-in, so switching domains means signed out)
  const home = APP_BASE;

  useEffect(() => {
    if (device === 'app') window.location.replace(home);
    else if (!signedIn) window.location.replace(loginUrl(publicSitePageReturnPath()));
  }, [device, signedIn, home]);
  // Android phones: open the app as soon as there is a code, or Google Play if it isn't installed
  useEffect(() => {
    if (device === 'android' && code) window.location.replace(androidOpenUrl(window.location.host, code));
  }, [device, code]);

  if (device === 'app' || !signedIn) return null;
  return <div className="flex min-h-dvh w-full items-center justify-center bg-background p-6 text-foreground" data-testid="connected-page" data-device={device}>
    <div className="flex w-full max-w-5xl flex-col gap-10 md:flex-row md:items-center md:justify-between">
      <section className="flex min-w-0 max-w-md flex-col items-start gap-4 [word-break:auto-phrase]">
        <p className="m-0 text-sm font-semibold text-muted-foreground">{t('appName')}</p>
        <h1 className="m-0 flex items-center gap-2 text-balance text-2xl font-semibold" data-testid="connected-title">
          <CheckIcon className="size-7 shrink-0 text-primary" />{t('connectedTitle', { name })}
        </h1>
        <p className="m-0 leading-relaxed text-muted-foreground">{t(device === 'computer' ? 'connectedBody' : 'connectedBodyPhone', { name })}</p>
        {device === 'iphone' ? <IphoneSteps /> : <>
          <Button asChild><a href={home} data-testid="connected-open">{t('connectedOpen')}</a></Button>
          <p className="m-0 text-sm text-muted-foreground">{t('connectedClose', { name })}</p>
        </>}
      </section>
      {device === 'computer' && <section className="flex shrink-0 gap-8 [word-break:auto-phrase]" data-testid="connected-qr">
        <figure className="m-0 flex w-36 flex-col items-center gap-2 text-center">
          <div className="size-32">{code && <QrCode value={handoffPageUrl(window.location.origin, code)} label={t('connectedAndroid')} testId="connected-qr-android" />}</div>
          {/* An extra step-name line under the iPhone QR: reserve a line of the same height so both sides' titles and descriptions line up */}
          <span className="invisible text-xs" aria-hidden>{t('connectedTestflight')}</span>
          <figcaption className="text-sm font-semibold">{t('connectedAndroid')}</figcaption>
          <p className="m-0 text-balance text-xs text-muted-foreground">{t('connectedAndroidHint')}</p>
        </figure>
        <figure className="m-0 flex w-[17rem] flex-col items-center gap-2 text-center">
          <div className="flex gap-3">
            <div className="flex w-32 flex-col items-center gap-2">
              <div className="size-32"><QrCode value={TESTFLIGHT_APP_URL} label={t('connectedTestflight')} testId="connected-qr-testflight" /></div>
              <span className="text-balance text-xs">{t('connectedTestflight')}</span>
            </div>
            <div className="flex w-32 flex-col items-center gap-2">
              <div className="size-32"><QrCode value={TESTFLIGHT_JOIN_URL} label={t('connectedInstall')} testId="connected-qr-install" /></div>
              <span className="text-balance text-xs">{t('connectedInstall')}</span>
            </div>
          </div>
          <figcaption className="text-sm font-semibold">{t('connectedIphone')}</figcaption>
          <p className="m-0 text-balance text-xs text-muted-foreground">{t('connectedIphoneHint')}</p>
        </figure>
      </section>}
    </div>
  </div>;
}
