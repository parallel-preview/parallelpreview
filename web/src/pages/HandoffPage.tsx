import { useEffect } from 'react';
import { I18nextProvider, useTranslation } from '../i18n/react';
import { applyPreferredThemeToRoot } from '../shell';
import { APP_BASE } from '../shell';
import { i18n, publicPageLang } from '../i18n/config';
import { androidOpenUrl, connectedDevice, handoffCodeFromPath, playStoreUrl } from '../lib/connectedLinks';
import { IphoneSteps } from '../components/connected/IphoneSteps';
import '../product.css';

// HandoffPage: the "Connected" page's Android QR URL (/m/<one-time sign-in code>) opened in a browser.
// Android phones with the app installed open the app directly via App Links and the app signs in with the code, never reaching here. Those that do arrive here:
// an Android browser calls the app via intent://, or goes to Google Play if it isn't installed (the referrer carries the code, signed in automatically once installed); iPhones and computers are told it's for Android. The code isn't redeemed here.

applyPreferredThemeToRoot();
void i18n.changeLanguage(publicPageLang());

export function HandoffPage() {
  useEffect(() => { (window as { __hideBootOverlay?: () => void }).__hideBootOverlay?.(); }, []);
  return <I18nextProvider i18n={i18n}><Handoff /></I18nextProvider>;
}

function Handoff() {
  const { t } = useTranslation();
  const device = connectedDevice(navigator, !!window.Capacitor?.isNativePlatform?.());
  const code = handoffCodeFromPath(window.location.pathname);
  useEffect(() => {
    if (device === 'app') window.location.replace(APP_BASE);
    else if (device === 'android') window.location.replace(code ? androidOpenUrl(window.location.host, code) : playStoreUrl());
  }, [device, code]);
  if (device === 'app') return null;
  return <div className="flex min-h-dvh w-full items-center justify-center bg-background p-6 text-foreground" data-testid="handoff-page" data-device={device}>
    <section className="flex w-full max-w-md flex-col gap-4 [word-break:auto-phrase]">
      <p className="m-0 text-sm font-semibold text-muted-foreground">{t('appName')}</p>
      {device === 'android' ? <p role="status" className="m-0">{t('handoffOpening')}</p> : <>
        <h1 className="m-0 text-balance text-2xl font-semibold">{t('handoffAndroidOnly')}</h1>
        {device === 'iphone' ? <IphoneSteps /> : <p className="m-0 leading-relaxed text-muted-foreground">{t('handoffDesktopHint')}</p>}
      </>}
    </section>
  </div>;
}
