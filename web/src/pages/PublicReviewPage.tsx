import { useCallback, useEffect, useState } from 'react';
import { I18nextProvider, useTranslation } from '../i18n/react';
import { applyPreferredThemeToRoot } from '../shell';
import { i18n, publicPageLang } from '../i18n/config';
import { api } from '../api/client';
import type { BoxSummary } from '../api/types';
import { BoxDetailPage } from './BoxDetailPage';
import { ReviewUsePage } from './ReviewUsePage';
import { activateReviewAccess, onReviewAccessRefused, parseReviewAccess, reviewAccess, reviewAccessExpiresAt } from '../lib/reviewAccess';
import { useRoute } from '../lib/router';
import { asleep } from '../lib/boxStatus';
import { BOX_REFRESH_MS } from '../lib/boxListCache';
import { warmReview } from '../lib/reviewWarm';
import { startPageSession } from '../lib/pageSession';
import { useBoxAwake } from '../lib/boxWake';
import { reviewWakeTarget } from '../lib/reviewTarget';
import { nextReviewUrl, openReviewBox } from '../lib/reviewOpen';
// The shell's styles (tailwind.css, App.css) are loaded by the app before it opens a public page (renderer main.tsx); a published plugin's host only accepts modules, so the shell CSS can't be imported
import '../product.css';

// PublicReviewPage: a shared handover link (/review/…): opens the box view directly, without initializing the member workspace or sending colleagues to sign in.
// Declared in @plugin's publicPages (site: 'app', no signedOut: whoever opens the link may be signed in to another account and still gets only this page) and bundled into the app domain's public-page entry.
// The box page (BoxDetailPage) and Use it (ReviewUsePage) are the same as when signed in; access comes from the handover token in the link (lib/reviewAccess).
// Sending feedback and marking reviewed both stay on the box page: the link keeps opening and accepting feedback until the AI hands over the next version, then follows to the new one (control redirects the link).

activateReviewAccess(parseReviewAccess(window.location.href));
// The review page doesn't mount the app-wide ThemeProvider: the boot script only swaps html's theme-* class while the color variables stay the light set,
// so people who prefer dark would see white text on a light background. Write the full color set from the same preference.
applyPreferredThemeToRoot();
void i18n.changeLanguage(publicPageLang());

export function PublicReviewPage() {
  // Public pages aren't loaded through the plugin (onload doesn't run): this page's session record starts here (lib/pageSession)
  useEffect(() => { (window as { __hideBootOverlay?: () => void }).__hideBootOverlay?.(); startPageSession(); }, []);
  return <I18nextProvider i18n={i18n}><PublicReview /></I18nextProvider>;
}

function PublicReview() {
  const { t } = useTranslation();
  const route = useRoute();
  const access = reviewAccess();
  const [box, setBox] = useState<BoxSummary | null>(null);
  const [failed, setFailed] = useState(!access);
  const [viewportHeight, setViewportHeight] = useState(() => window.visualViewport?.height || window.innerHeight);
  useEffect(() => {
    const measure = () => setViewportHeight(window.visualViewport?.height || window.innerHeight);
    window.visualViewport?.addEventListener('resize', measure);
    window.addEventListener('resize', measure);
    return () => { window.visualViewport?.removeEventListener('resize', measure); window.removeEventListener('resize', measure); };
  }, []);
  // When the wait started after a failed read: requests get cut while a box moves hosts or is restored from archive; the screen says "Opening" and reads again on its own (lib/reviewOpen)
  const [opening, setOpening] = useState(0);
  const reload = useCallback(async () => {
    if (!access) return;
    const value = await api.reviewBox(access.token, access.boxId);
    setBox(value);
    setFailed(false);
  }, [access]);
  // control refused this link (handover voided, box removed, expired): whichever request hits it first, the whole page becomes "Link ended" instead of keeping the box page
  useEffect(() => onReviewAccessRefused(() => setFailed(true)), []);
  useEffect(() => {
    if (!access) return;
    let alive = true;
    void openReviewBox(() => api.reviewBox(access.token, access.boxId), (since) => { if (alive) setOpening(since); }, () => !alive)
      .then((value) => {
        if (!value) return;
        // The same box handed over a newer version after this link's one: open the newer one directly
        const next = nextReviewUrl(value, access.reviewId);
        if (next) { window.location.replace(next); return; }
        setOpening(0);
        setBox(value);
      })
      .catch(() => { if (alive) setFailed(true); });
    return () => { alive = false; };
  }, [access]);
  // While open, this page reloads the box every 5 seconds like the app's box page: sent feedback, reviewed state, and the AI's next version from the feedback all show up here.
  // Reading continues even after the link ended: when the same box hands over a new version, the link follows to it, and once readable the box page comes back.
  // Past the expiry the link was signed with, control no longer accepts it, so reading stops.
  const watching = !!access && (!!box || failed);
  useEffect(() => {
    if (!watching || !access) return;
    const id = window.setInterval(() => {
      if (Date.now() >= reviewAccessExpiresAt(access)) { window.clearInterval(id); return; }
      reload().catch(() => { /* read again next round */ });
    }, BOX_REFRESH_MS);
    return () => window.clearInterval(id);
  }, [watching, access, reload]);
  // Preload the handover: when the box is awake, open the product page hidden in advance so "Use it" shows it instantly (lib/reviewWarm.ts).
  // Only called when the box, version or status changes, not on every 5-second reload of the same data
  const warmKey = box ? `${box.id}/${box.review?.id || ''}/${box.status}` : '';
  useEffect(() => {
    if (box) warmReview(box, true);
  }, [warmKey]); // eslint-disable-line react-hooks/exhaustive-deps
  // Someone who came in via the link having this page open counts as in use: a frozen box is woken (its phone comes back too) and an awake one checks in every minute (lib/boxWake), until the part this handover needs is up
  // (for a web handover, the box being awake). Stops once the link is invalid.
  const awake = useBoxAwake(box && access && !failed ? access.boxId : '', access?.token || '', box ? reviewWakeTarget(box) : 'screen', asleep(box?.status), reload, box?.status === 'archived');
  return <div className="flex h-dvh min-h-0 w-full flex-col bg-background text-foreground" style={{ maxHeight: viewportHeight }} data-testid="public-review">
    {failed ? <div role="status" className="m-auto flex max-w-md flex-col gap-2 p-6 text-center" data-testid="public-review-unavailable">
        <p>{t('reviewPublicUnavailable')}</p>
        <p className="text-sm text-muted-foreground">{t(access && Date.now() < reviewAccessExpiresAt(access) ? 'reviewPublicUnavailableFollow' : 'reviewPublicUnavailableNext')}</p>
      </div>
      : !box || !access ? <OpeningWait since={opening} />
      : route.name === 'box' && route.view === 'use' ? <ReviewUsePage box={box} token={access.token} />
      : <BoxDetailPage box={box} token={access.token} onReload={reload} awake={awake} />}
  </div>;
}

// OpeningWait: the box hasn't been read yet: at first just "Opening"; while retrying after a failed read it shows seconds waited and that there's no need to refresh
function OpeningWait({ since }: { since: number }) {
  const { t } = useTranslation();
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    if (!since) return;
    const timer = window.setInterval(() => setNow(Date.now()), 1_000);
    return () => window.clearInterval(timer);
  }, [since]);
  const seconds = since ? Math.max(1, Math.round((now - since) / 1_000)) : 0;
  return <div role="status" className="m-auto flex max-w-md flex-col gap-2 p-6 text-center" data-testid="public-review-opening">
    <p>{t('reviewOpening')}</p>
    {since > 0 && <p className="text-sm text-muted-foreground">{t('reviewOpeningRetry', { seconds })}</p>}
  </div>;
}
