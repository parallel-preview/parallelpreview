import { useEffect, type ReactNode } from 'react';
import { I18nextProvider, useTranslation } from '../i18n/react';
import { Button } from '../shell';
import { applyPreferredThemeToRoot } from '../shell';
import { DesignUnitView } from '../components/boxes/DesignUnitView';
import { DesignMissing } from '../components/boxes/DesignMissing';
import { DesignScreen } from '../components/boxes/DesignScreen';
import { useDesign } from '../lib/useDesigns';
import { openInAppLink } from '../lib/designAccess';
import { i18n, resolveAppLang } from '../i18n/config';
import type { Design } from '../api/types';
// The shell's styles (tailwind.css, App.css) are loaded by the app before it opens a public page (renderer main.tsx); a published plugin's host only accepts modules, so the shell CSS can't be imported
import '../product.css';

// PublicDesignPage: a signed-out visitor opening a design page (/design/<dsg_…>): designs are public, viewable by anyone with the link and meant to be shared.
// Declared in @plugin's publicPages (site: 'app', signedOut: true) and bundled into the app domain's public-page entry; signed-in visitors get the app's design page (DesignPage) as usual.
// No member workspace or plugin host: the content is the design page's block (DesignUnitView); viewing, circling, talking and typing all work signed out (the design API only needs the dsg_ id),
// and sending goes to the AI that drew it, recorded as a guest (this device's guest id and the name left, lib/reportSender.ts); no linked box and no final button. New AI versions still appear every 5 seconds.
// Mobile browsers (app installed but opened in a browser, or a web view inside a chat app) get "Open in app" in the menu the title opens (lib/designAccess.ts); computers and the app don't.
// Language: the URL's ?lang= or the browser language (no account to read); theme follows this device's last choice (dark by default).

applyPreferredThemeToRoot();
void i18n.changeLanguage(resolveAppLang(new URLSearchParams(window.location.search).get('lang') || navigator.language));

export function PublicDesignPage() {
  useEffect(() => { (window as { __hideBootOverlay?: () => void }).__hideBootOverlay?.(); }, []);
  const designId = window.location.pathname.match(/^\/design\/(dsg_[A-Za-z0-9_-]+)\/?$/)?.[1] || '';
  return <I18nextProvider i18n={i18n}><PublicDesign designId={designId} /></I18nextProvider>;
}

function PublicDesign({ designId }: { designId: string }) {
  const { t } = useTranslation();
  const { designs, failed, missing, reload } = useDesign('', designId);
  const latest = designs?.reduce<Design | undefined>((newest, design) => !newest || design.version > newest.version ? design : newest, undefined);
  // The mobile app can open this page while signed out too: already in the app, so no "Open in app"
  const openInApp = window.Capacitor?.isNativePlatform?.() ? null : openInAppLink(designId, window.location.href, navigator);
  const openRow = openInApp && <a className="draft-canvas-menu-row" href={openInApp} data-testid="public-design-open-app">{t('designOpenInApp')}</a>;
  // Same title bar height and background as the design page: topic, a small "Draft" line below it, then the canvas's version, view and tools; a phone only gets one line with the topic and version. No back button (no list to go back to)
  const bar = (controls: ReactNode, heading?: ReactNode) => <header className="flex min-h-[52px] shrink-0 items-center gap-3 border-b border-border bg-card px-4">
    {heading || <div className="flex min-w-0 flex-1 flex-col justify-center">
      <h1 className="truncate text-[15px] font-semibold" data-testid="public-design-topic">{latest?.topic || ''}</h1>
      {latest && <span className="truncate text-xs text-muted-foreground">{t('boxUnit_draft')}</span>}
    </div>}
    {controls}
    {!heading && openInApp && <Button asChild variant="outline" size="sm" className="shrink-0"><a href={openInApp} data-testid="public-design-open-app">{t('designOpenInApp')}</a></Button>}
  </header>;
  return <DesignScreen className="h-dvh w-full text-foreground" data-testid="public-design" data-design-id={designId}>
    {!designId || (missing && !designs) ? <>{bar(null)}<DesignMissing /></>
    : <DesignUnitView key={designId} token="" owner="guest" designs={designs} failed={failed} onRetry={() => void reload()}
      topic={latest?.topic || ''} onTopicChange={() => {}} manage={false} menu={openRow} bar={({ controls, heading }) => bar(controls, heading)} />}
  </DesignScreen>;
}
