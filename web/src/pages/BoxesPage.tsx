import { useCallback, useEffect, useMemo, useState } from 'react';
import { useTranslation } from '../i18n/react';
import { Button, Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle, requireLogin, setPublicPageHead, useIsSignedIn, usePublicPageRoute } from '../shell';
import { BoxCard } from '../components/boxes/BoxCard';
import { GuestExamples } from '../components/boxes/GuestExamples';
import { CopyBlock } from '../components/common/CopyBlock';
import { api } from '../api/client';
import { useAuthStore } from '../stores/authStore';
import { takeOverPath, takeoverTokenFromUrl, useTakeoverStore } from '../stores/takeoverStore';
import { boxPath, boxUsePath, navigate, useRoute } from '../lib/router';
import { closeWarmReview, syncWarmReviews } from '../lib/reviewWarm';
import { useWakeAhead } from '../lib/wakeAhead';
import { sleepingBoxes, useReviewWake, wakeAllCounts } from '../lib/reviewWake';
import { BOX_REFRESH_MS, loadBoxes, subscribeBoxes } from '../lib/boxListCache';
import type { BoxSummary } from '../api/types';
import BoxIcon from '../assets/icon_box_24.svg?react';
import { entryProject, productTabs, readProductChoice, readyEntries, saveProductChoice, shownProduct, waitingBoxes } from '../lib/boxTabs';
import { aiWaitingForYou, stopConfirmKey, stopDeletesForGood } from '../lib/boxStatus';
import { DesignRow, ReadyTags } from '../components/boxes/DesignCells';
import { useOpenDesigns } from '../lib/useDesigns';
import { type BoxUnit, readyTags } from '../lib/designs';
import { isDesignFinal, useDesignLocal } from '../lib/designLocal';
import { clearBoxes } from '../lib/clearBoxes';

// BoxesPage: home: a row of finished work waiting for you to review as a user, not a row of machines to supervise. Lists only what waits for you (grouping in lib/boxTabs.ts):
//   Sandbox  the agent handed over (sandbox_review) and wants you to use the product, or is stuck and needs you to operate its screen: the card's left shows the product as handed over,
//            the right shows name, status, and "Close" / "Use it" (components/boxes/BoxCard.tsx).
//   Draft    drafts not yet final (lib/designs.ts), listed together with sandboxes, newest on top; they leave once final, or 3 days after the latest version was drawn
//            (decided by control's GET /v1/designs?status=open). Each row's "⋯" can delete that design directly.
//
// The first level is product tabs: grouped by the box's project, those without one under "Uncategorized", the count being that product's items waiting for you; the chosen tab is remembered on this device.
// The second level is a row of tags "Sandbox / Draft", showing only those on this page; tap one to show only that kind, tap again to clear (components/boxes/DesignCells.tsx).
// At the far right of the tag row is "Clear": after one confirmation it closes every sandbox listed on this page, leaving drafts alone (lib/clearBoxes.ts).
// Left of "Clear" is "Wake all boxes": shown only when frozen or archived boxes are waiting for you; after one confirmation (how many boxes, how many restored from archive count as use) it wakes
// the boxes waiting for you on every product tab and confirms their handover pages open; the button turns into progress and a push is sent when done; pressing it while waking asks whether to stop (lib/reviewWake.ts).


export function BoxesPage() {
  const { t } = useTranslation();
  // Name and full explanation for the public tool page (/p/parallelsandbox), in this page's language; untouched inside the app
  const publicRoute = usePublicPageRoute();
  useEffect(() => {
    if (publicRoute.path !== '/') return;
    setPublicPageHead({ title: t('publicPageTitle'), about: t('publicPageAbout') });
  }, [publicRoute.path, publicRoute.lang, t]);
  const token = useAuthStore((s) => s.session?.token || '');
  const tenantId = useAuthStore((s) => s.session?.user.tenantId || '');
  // Public page visitors (/p/parallelsandbox): no ParallelPreview account, so the list isn't read or awaited; just two examples and the getting-started line
  const guest = !useIsSignedIn() && !token;
  const route = useRoute();
  const focusBoxId = route.name === 'box' ? route.boxId : '';
  const takeovers = useTakeoverStore((s) => s.takeovers);
  const connect = useTakeoverStore((s) => s.connect);
  const [loadError,setLoadError]=useState(false);
  const [boxes, setBoxes] = useState<BoxSummary[] | null>(null);
  // The product tab remembered on this device; once a tab is tapped, that's the one
  const remembered = useMemo(() => readProductChoice(tenantId), [tenantId]);
  const [picked, setPicked] = useState<{ tenantId: string; project: string } | null>(null);
  const [tagChoice, setTagChoice] = useState<BoxUnit | null>(null);
  const openDesigns = useOpenDesigns(token);
  const local = useDesignLocal();
  const [now, setNow] = useState(Date.now());
  const [busy, setBusy] = useState<string | null>(null);
  const [clearOpen, setClearOpen] = useState(false);
  const [clearing, setClearing] = useState<{ done: number; total: number } | null>(null);
  const [clearFailed, setClearFailed] = useState(0);
  // Wake-all confirmation: start asks before starting, stop asks whether to stop when pressed while waking
  const [wakeAsk, setWakeAsk] = useState<'start' | 'stop' | null>(null);

  const load = useCallback(async () => {
    if (!token) return;
    try {
      await loadBoxes(token, tenantId);
      setLoadError(false);
    } catch {
      setLoadError(true);
    }
  }, [token, tenantId]);
  // The list read is swapped in here, including what the box page reads (lib/boxListCache): marking reviewed on a box page and swiping back shows the new list already
  useEffect(() => subscribeBoxes(tenantId, setBoxes), [tenantId]);

  // Preload handovers: when an awake box hands over a web review, open the product page hidden in advance so "Use it" doesn't wait for it to load (lib/reviewWarm.ts).
  // While the person is on a box page (including Use it), that box's is opened first; the list page stays mounted, so it's maintained here on every refresh.
  useEffect(() => {
    if (boxes) syncWarmReviews(boxes, focusBoxId);
  }, [boxes, focusBoxId]);
  // Sign-out, account switch, leaving the list (settings): close the preloaded page too
  useEffect(() => () => closeWarmReview(), [tenantId]);

  useEffect(() => {
    if (token) connect(token);
  }, [token, connect]);

  useEffect(() => {
    load();
    const id = setInterval(load, BOX_REFRESH_MS);
    return () => clearInterval(id);
  }, [load]);

  useEffect(() => {
    const id = setInterval(() => setNow(Date.now()), 1000);
    return () => clearInterval(id);
  }, []);

  const all = boxes || [];
  // Designs not yet final: those just finalized or deleted on this device are removed immediately, without waiting for the 5-second reload
  const designs = (openDesigns.designs || []).filter((design) => !local.deleted[design.designId] && !isDesignFinal(design, local.final));
  const entries = readyEntries(waitingBoxes(all), designs);
  const tabs = productTabs(entries);
  const product = shownProduct(tabs, picked?.tenantId === tenantId ? picked.project : remembered);
  const productName = product || t('boxesProjectNone');
  const mine = entries.filter((entry) => entryProject(entry) === product);
  const mineBoxes = mine.flatMap((entry) => entry.type === 'box' ? [entry.box] : []);
  const tagCounts = { sandbox: mineBoxes.length, draft: mine.length - mineBoxes.length };
  const tags = readyTags(tagCounts);
  // If the chosen kind isn't on this page (design finalized, sandbox reviewed, switched to a product without that kind), the tag disappears and filtering resets
  const tag = tagChoice && tags.includes(tagChoice) ? tagChoice : null;
  const shown = tag ? mine.filter((entry) => (entry.type === 'box') === (tag === 'sandbox')) : mine;
  // Clear closes the sandboxes listed on this page
  const listedBoxes = tag === 'draft' ? [] : mineBoxes;
  const purge = listedBoxes.filter((box) => stopDeletesForGood(box.status)).length;
  const loading = !guest && (boxes === null || (!openDesigns.designs && !openDesigns.failed));
  // Wake all boxes: wakes those waiting for you on every product tab, not just this page
  const reviewWake = useReviewWake(token);
  const sleeping = sleepingBoxes(waitingBoxes(all)).length;
  const showWakeAll = reviewWake.running || reviewWake.starting || sleeping > 0;
  const wakeCounts = wakeAllCounts(waitingBoxes(all));

  // On opening the app, returning to foreground, switching product tab, or returning to the list from a box page: wake the first two frozen handovers on this page so tapping them doesn't wait (lib/wakeAhead.ts).
  // After reviewing one and returning to the list, the next is already among the first two. Once awake, the effect above preloads the product page.
  useWakeAhead(token, boxes === null ? null : mineBoxes, focusBoxId ? null : product);

  const pickProduct = (project: string) => {
    setPicked({ tenantId, project });
    saveProductChoice(tenantId, project);
  };

  // The wake confirmation closes with the current state: when asking to start, the button disappeared (nothing frozen left) or it started elsewhere; when asking to stop, this round finished
  useEffect(() => {
    if (wakeAsk === 'start' && (!showWakeAll || reviewWake.running)) setWakeAsk(null);
    if (wakeAsk === 'stop' && !reviewWake.running) setWakeAsk(null);
  }, [wakeAsk, showWakeAll, reviewWake.running]);
  const confirmWake = () => {
    if (wakeAsk === 'start') reviewWake.start();
    else if (wakeAsk === 'stop') reviewWake.stop();
    setWakeAsk(null);
  };

  // Clear: if this page's sandboxes all disappear while the confirmation is open (closed elsewhere), the confirmation closes too
  useEffect(() => {
    if (clearOpen && !clearing && listedBoxes.length === 0) setClearOpen(false);
  }, [clearOpen, clearing, listedBoxes.length]);
  const openClear = () => {
    setClearFailed(0);
    setClearOpen(true);
  };
  const closeClear = () => {
    if (!clearing) setClearOpen(false);
  };
  const clear = async () => {
    if (!token || clearing || listedBoxes.length === 0) return;
    const ids = listedBoxes.map((box) => box.id);
    setClearFailed(0);
    setClearing({ done: 0, total: ids.length });
    try {
      const failed = await clearBoxes(token, ids, () => setClearing((progress) => progress && { ...progress, done: progress.done + 1 }));
      await load();
      // Those not closed remain on this page: the confirmation stays to say how many weren't closed, and pressing again retries
      if (failed.length === 0) setClearOpen(false);
      else setClearFailed(failed.length);
    } finally {
      setClearing(null);
    }
  };

  const renderBox = (box: BoxSummary) => (
    <BoxCard
      key={box.id}
      box={box}
      token={token}
      aiWaiting={aiWaitingForYou(box.id, takeovers)}
      now={now}
      busy={busy === box.id}
      onOpen={() => openBox(box)}
      onUse={() => useReview(box)}
      onTakeOver={() => void takeOver(box)}
      onStop={() => void stop(box)}
    />
  );

  // openBox: opens the read-only full page; if you took over and haven't handed back, return to that page to continue.
  const openBox = (box: BoxSummary) => {
    const own = takeovers.find((tk) => tk.boxId === box.id && tk.byHuman);
    const target = own ? takeoverTokenFromUrl(own.takeoverUrl) : null;
    navigate(target ? boxPath(target.boxId, target.token) : boxPath(box.id, ''));
  };

  const withBusy = async (id: string, fn: () => Promise<void>) => {
    setBusy(id);
    try {
      await fn();
    } finally {
      setBusy(null);
    }
  };

  const takeOver = (box: BoxSummary) =>
    withBusy(box.id, async () => {
      if (!token) return;
      const path = await takeOverPath(token, box.id, takeovers);
      if (path) navigate(path);
    });

  // Try it: web products open the product URL; phone and desktop apps have no URL, the product is on the box screen, so take the person straight in with input control.
  const useReview = (box: BoxSummary) => navigate(boxUsePath(box.id));

  // Guests sign in before copying: once pasted to the AI it opens boxes and uses credits, and boxes must open in their own account for results to show up here
  const loginToStart = () => requireLogin({ reason: t('boxesStartLoginReason') });

  const stop = async (box: BoxSummary) => {
    if (!token || !window.confirm(t(stopConfirmKey(box.status)))) return;
    await withBusy(box.id, async () => {
      await api.stopBox(token, box.id);
      await load();
    });
  };

  return (
    <div className="flex h-full w-full flex-col">
      {/* Product tabs and tags are fixed at the top together, outside the scroll area: inside the list they'd scroll away and people would think they're gone.
          12px below so the list isn't cut off flush when scrolling up; the scroll area's top is 12px less, so at rest the distance below is 16px.
          Both reserve the scrollbar space so the left and right edges line up on desktop.
          Neither row wraps: with many products, narrow phones, or English/Japanese that doesn't fit, they scroll sideways instead of being cut off. "Clear" sits at the far right of the tag row and doesn't scroll. */}
      {tabs.length > 0 && (
        <div className="shrink-0 overflow-hidden [scrollbar-gutter:stable]" data-testid="boxes-tab-bar">
          <div className="mx-auto flex w-full max-w-3xl flex-col gap-3 px-4 pb-3 pt-0 sm:px-6 sm:pt-2">
            <nav className="flex min-w-0 items-center gap-1 overflow-x-auto overscroll-x-contain [scrollbar-width:none] [&::-webkit-scrollbar]:hidden" data-testid="product-tabs">
              {tabs.map((item) => (
                <Button
                  key={item.project ? `project:${item.project}` : 'project-none'}
                  variant={item.project === product ? 'secondary' : 'ghost'}
                  size="sm"
                  className="shrink-0"
                  onClick={() => pickProduct(item.project)}
                  data-testid="product-tab"
                  data-project={item.project}
                  aria-current={item.project === product ? 'page' : undefined}
                >
                  <span data-testid="product-tab-name">{item.project || t('boxesProjectNone')}</span>
                  <span className="ml-1 text-[12px] text-muted-foreground" data-testid="product-tab-count">{item.count}</span>
                </Button>
              ))}
            </nav>
            {tags.length > 0 && (
              <div className="flex items-center gap-2" data-testid="ready-tag-row">
                <div className="min-w-0 flex-1">
                  <ReadyTags tags={tags} active={tag} counts={tagCounts} onChange={setTagChoice} />
                </div>
                {showWakeAll && (
                  <Button variant="ghost" size="sm" className={listedBoxes.length > 0 ? 'shrink-0' : '-mr-2.5 shrink-0'}
                    onClick={() => setWakeAsk(reviewWake.running ? 'stop' : 'start')}
                    disabled={reviewWake.starting || reviewWake.stopping} data-testid="boxes-wake-all">
                    {reviewWake.running && reviewWake.round ? t('boxesWakingAll', { done: reviewWake.round.done, total: reviewWake.round.total }) : t('boxesWakeAll')}
                  </Button>
                )}
                {listedBoxes.length > 0 && (
                  <Button variant="ghost" size="sm" className="-mr-2.5 shrink-0" onClick={openClear} data-testid="boxes-clear">{t('boxesClear')}</Button>
                )}
              </div>
            )}
          </div>
        </div>
      )}
      {/* The list scrolls to the very bottom of the screen and into the bottom safe area: the safe area is padded inside the scroll content, so the last card stops above it when scrolled to the end */}
      <div className="min-h-0 flex-1 overflow-y-auto [scrollbar-gutter:stable]" style={{ paddingBottom: 'var(--app-inset-bottom)' }} data-testid="boxes-scroll">
      <div className="mx-auto flex w-full max-w-3xl flex-col gap-4 px-4 pb-4 pt-1 sm:px-6 sm:pb-6">

      {loadError && <div role="alert" className="flex items-center gap-3 px-4 py-3 text-destructive">{t('authErrorNetwork')}<Button variant="ghost" onClick={()=>void load()}>{t('retry')}</Button></div>}

      {reviewWake.failed && <div role="alert" className="flex items-center gap-3 px-4 py-3 text-destructive" data-testid="boxes-wake-all-failed">
        {t(reviewWake.failed === 'stop' ? 'boxesWakeStopFailed' : 'boxesWakeAllFailed')}
        <Button variant="ghost" onClick={reviewWake.failed === 'stop' ? reviewWake.stop : reviewWake.start}>{t('retry')}</Button>
      </div>}

      {openDesigns.failed && !openDesigns.designs && <div role="alert" className="flex items-center gap-3 px-4 py-3 text-destructive">{t('authErrorNetwork')}<Button variant="ghost" onClick={() => void openDesigns.reload()}>{t('retry')}</Button></div>}

      {shown.length > 0 ? (
        <ul className="flex flex-col gap-3" data-testid="box-list">
          {shown.map((entry) => entry.type === 'box' ? renderBox(entry.box)
            : <DesignRow key={entry.design.id} design={entry.design} boxes={all} now={now} token={token} />)}
        </ul>
      ) : loading ? (
        <p role="status" className="px-1 text-[13px] text-muted-foreground">{t('loading')}</p>
      ) : guest ? (
        <>
          <GuestExamples now={now} />
          <StartPrompt beforeCopy={loginToStart} />
        </>
      ) : (
        <div className="flex flex-col items-center gap-2 rounded-[12px] bg-card px-6 py-12 text-center" data-testid="boxes-empty">
          <BoxIcon className="size-8 text-muted-foreground" />
          <div className="text-[14px] font-medium">{t('boxesEmpty')}</div>
          <div className="max-w-sm text-[13px] text-muted-foreground">{t('boxesEmptyHint')}</div>
          {all.length===0 && <div className="mt-3 w-full max-w-md text-left"><StartPrompt /></div>}
        </div>
      )}
      </div>
      </div>
      {/* Wake-all confirmation: before starting, says how many will wake and how many restored from archive count as use; pressing while waking asks whether to stop, and those already awake stay */}
      <Dialog open={wakeAsk === 'start'} onOpenChange={(open) => { if (!open) setWakeAsk(null); }}>
        <DialogContent showCloseButton={false} data-testid="boxes-wake-dialog">
          <DialogHeader>
            <DialogTitle>{t('boxesWakeAllTitle', { n: wakeCounts.total })}</DialogTitle>
            <DialogDescription>{t('boxesWakeAllBody', { n: wakeCounts.total })}</DialogDescription>
          </DialogHeader>
          {wakeCounts.archived > 0 && <p className="m-0 text-sm text-destructive-text" data-testid="boxes-wake-archived">{t('boxesWakeAllArchived', { n: wakeCounts.archived })}</p>}
          <DialogFooter>
            <Button variant="outline" onClick={() => setWakeAsk(null)} data-testid="boxes-wake-cancel">{t('cancel')}</Button>
            <Button onClick={confirmWake} data-testid="boxes-wake-confirm">{t('boxesWakeAllConfirm')}</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
      <Dialog open={wakeAsk === 'stop'} onOpenChange={(open) => { if (!open) setWakeAsk(null); }}>
        <DialogContent showCloseButton={false} data-testid="boxes-wake-stop-dialog">
          <DialogHeader>
            <DialogTitle>{t('boxesWakeStopTitle')}</DialogTitle>
            <DialogDescription>{t('boxesWakeStopBody')}</DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" onClick={() => setWakeAsk(null)} data-testid="boxes-wake-stop-cancel">{t('boxesWakeStopKeep')}</Button>
            <Button variant="destructive" onClick={confirmWake} data-testid="boxes-wake-stop-confirm">{t('boxesWakeStop')}</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
      {/* Clear confirmation: how many close at once, recoverable within 7 days; archived ones are called out as permanently deleted. While closing the button shows progress, and failures are reported here */}
      <Dialog open={clearOpen} onOpenChange={(open) => { if (!open) closeClear(); }}>
        <DialogContent showCloseButton={false} data-testid="boxes-clear-dialog">
          <DialogHeader>
            <DialogTitle>{t('boxesClearTitle', { project: productName })}</DialogTitle>
            <DialogDescription>{t('boxesClearBody', { n: listedBoxes.length })}</DialogDescription>
          </DialogHeader>
          {purge > 0 && <p className="m-0 text-sm text-destructive-text" data-testid="boxes-clear-purge">{t('boxesClearPurge', { n: purge })}</p>}
          {clearFailed > 0 && <p role="alert" className="m-0 text-sm text-destructive-text" data-testid="boxes-clear-failed">{t('boxesClearFailed', { n: clearFailed })}</p>}
          <DialogFooter>
            <Button variant="outline" onClick={closeClear} disabled={!!clearing} data-testid="boxes-clear-cancel">{t('cancel')}</Button>
            <Button variant="destructive" onClick={() => void clear()} disabled={!!clearing} data-testid="boxes-clear-confirm">
              {clearing ? t('boxesClearing', clearing) : t('boxesClear')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  );
}

// StartPrompt: for someone without any box the starting point is their own AI, so give the website's quickstart line directly
function StartPrompt({ beforeCopy }: { beforeCopy?: () => Promise<boolean> }) {
  const { t } = useTranslation();
  return (
    <div className="flex flex-col gap-2" data-testid="boxes-start">
      <div className="text-[13px]">{t('boxesStartHint')}</div>
      <CopyBlock text={t('boxesStartPrompt')} testId="boxes-start-prompt" beforeCopy={beforeCopy} />
    </div>
  );
}
