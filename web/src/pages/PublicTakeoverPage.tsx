import { useEffect } from 'react';
import { I18nextProvider } from '../i18n/react';
import { applyPreferredThemeToRoot } from '../shell';
import { i18n, publicPageLang } from '../i18n/config';
import { TakeoverView } from '../components/takeover/TakeoverView';
import { useRoute } from '../lib/router';
// The shell's styles (tailwind.css, App.css) are loaded by the app before it opens a public page (renderer main.tsx); a published plugin's host only accepts modules, so the shell CSS can't be imported
import '../product.css';

// PublicTakeoverPage: a takeover link (/box/<id>?t=…) opens only the screen it authorizes, with no separate member-workspace sign-in.
// Declared in @plugin's publicPages (site: 'app', no signedOut: signed-in visitors opening a takeover link get this page too) and bundled into the app domain's public-page entry.
// Language: the one chosen in the app, the URL's ?lang= (takeover URLs carry the account language), or the browser language; theme follows this device's last choice.
// ?view=screen: draws only the box screen, without the status bar and hand-back button (an embedding app's cloud computer sign-in screen opens it inside the app and draws the title and "I'm signed in" itself).

applyPreferredThemeToRoot();
void i18n.changeLanguage(publicPageLang());

export function PublicTakeoverPage() {
  useEffect(() => { (window as { __hideBootOverlay?: () => void }).__hideBootOverlay?.(); }, []);
  const route = useRoute();
  const screenOnly = new URLSearchParams(window.location.search).get('view') === 'screen';
  return <I18nextProvider i18n={i18n}><div className="flex h-dvh min-h-0 w-full flex-col bg-background text-foreground" data-testid="public-takeover">
    {route.name === 'box' && route.token
      ? <TakeoverView boxId={route.boxId} token={route.token} embedded={false} screenOnly={screenOnly} />
      : <p role="status" className="m-auto p-6 text-sm">{i18n.t('takeoverMissingToken')}</p>}
  </div></I18nextProvider>;
}
