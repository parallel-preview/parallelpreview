import { useEffect, useState } from 'react';
import { useTranslation } from '../i18n/react';
import type { BoxSummary, ScreenOrientation } from '../api/types';
import { api } from '../api/client';
import { Button, ToggleGroup, ToggleGroupItem, iconRegistry } from '../shell';
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuLabel, DropdownMenuSeparator, DropdownMenuTrigger } from '../host/ui/dropdown-menu';
import { reviewRounds, reportReceipts, withSentReceipt } from '../lib/reviewRounds';
import { useBoxRunning } from '../lib/boxRunning';
import { DesignUnitView } from '../components/boxes/DesignUnitView';
import { BoxPageBar } from '../components/boxes/BoxPageBar';
import { BoxLiveScreen } from '../components/boxes/BoxLiveScreen';
import { MediaViewer } from '../components/boxes/MediaViewer';
import { SelfTestView } from '../components/boxes/SelfTestView';
import { ReviewThread } from '../components/boxes/ReviewThread';
import { conversationApps, sendWhereKey } from '../lib/conversationApps';
import { useAuthStore } from '../stores/authStore';
import { takeOverPath, useTakeoverStore } from '../stores/takeoverStore';
import { asleep, boxTitle, stopConfirmKey } from '../lib/boxStatus';
import { boxScreen } from '../lib/voice/polish';
import { hasScreen } from '../lib/boxTabs';
import { boxPublishPath, boxScreenPath, boxUsePath, navigate, pushLayer } from '../lib/router';
import { useBoxTimeline } from '../lib/useBoxTimeline';
import { mediaKey, stepKey } from '../lib/boxMedia';
import { isSelfTest, selfTestOf } from '../lib/selfTest';
import { reviewTarget } from '../lib/reviewTarget';
import { reportDraftKey } from '../shell';
import { useReportComposer } from '../lib/useReportComposer';
import type { ReportTarget } from '../lib/useReportReceipt';
import { isPublishAccessToken, isReviewAccessToken, reviewAccess, reviewBack, reviewDraftOwner } from '../lib/reviewAccess';
import { deviceAccountToken } from '../lib/reportSender';
import { boxUnits, initialUnit, type BoxUnit } from '../lib/designs';
import { useBoxDesigns } from '../lib/useDesigns';
import { PublishSheet, publishSummary } from '../components/boxes/PublishSheet';
import { usePublish } from './PublishPage';
import { usePendingClaims } from '../lib/testerClaims';
import { BoxWaking } from '../components/boxes/BoxWaking';
import type { BoxAwake } from '../lib/boxWake';
import { reviewSettled } from '../lib/reviewSettled';
import { useReviewTwin } from '../lib/reviewTwin';
import { PastTwinPicks, TwinPicks } from '../components/boxes/TwinPicks';

// Each row of the box page's "⋯" menu: same text size and spacing as home's gear menu
const menuItem = 'px-3 py-2 text-[0.875rem]';
const NextIcon = iconRegistry['chevron-right'] ?? (() => null);

// awake is the waking/check-in state from the layer that opened this box (BoxPage, handover link; lib/boxWake): while frozen or waking, the screen area says what it's waiting for, then returns to the normal view once awake.
export function BoxDetailPage({ box, token, onReload, awake }: { box: BoxSummary; token: string; onReload: () => Promise<void>; awake?: BoxAwake }) {
  const { t } = useTranslation();
  const frozen = asleep(box.status);
  const waking = !!awake && (frozen || !!awake.wait || !!awake.error);
  const wakingCard = awake && <BoxWaking awake={awake} frozen={frozen} className="rounded-xl bg-muted" />;
  // The live container follows the aspect ratio of what is actually shown (reported by ScreenView); before there is a picture, estimate from the box's orientation
  const [liveAspect, setLiveAspect] = useState(box.orientation === 'portrait' ? 390 / 844 : 8 / 5);
  const memberTenantId = useAuthStore((s) => s.session?.user.tenantId || '');
  const tenantId = reviewDraftOwner(box.id) || memberTenantId;
  const guest = isReviewAccessToken(token);
  // A tester who came in through a link sent out for testing: a reward and slots line at the top, and a Send button under the report that sends to whoever published the test
  const tester = isPublishAccessToken(token);
  usePendingClaims(box.id, token, tester);
  // The publisher: "Send out to test" next to "Use it", with a "Tests sent out" line under the buttons
  const publishing = usePublish(token, box.id, !guest);
  const [publishOpen, setPublishOpen] = useState(false);
  const openPublish = publishing.state?.publish && !publishing.state.publish.closedAt ? publishing.state.publish : null;
  // The draft/sandbox row: only when this box has drafts; with no drafts, or for a guest via a shared link, the row is absent and the page is just the sandbox tab.
  // Defaults to sandbox; arriving from a design page's box line (?unit=draft&topic=) opens the draft tab on that design.
  const units = guest ? [] : boxUnits(box);
  const [entry] = useState(() => initialUnit(window.location.search, units));
  const [unitChoice, setUnitChoice] = useState<BoxUnit>(entry.unit);
  const unit: BoxUnit = units.includes(unitChoice) ? unitChoice : 'sandbox';
  // Which design the draft tab has selected: still the same one after switching to sandbox and back
  const [topic, setTopic] = useState(entry.topic);
  const designs = useBoxDesigns(token, box.id, unit === 'draft');
  const takeovers = useTakeoverStore((s) => s.takeovers);
  // The handover is still waiting for review (a missing status counts as waiting). A handover link carries that link's version: closed with "Reviewed, approved" it is passed; closed by sending a report it is neither
  const waiting = !!box.review && (box.review.status || 'waiting') === 'waiting';
  const passed = !!box.review?.passed;
  const request = waiting ? undefined : takeovers.find((item) => item.boxId === box.id && !item.byHuman && (item.status === 'waiting' || item.status === 'active'));
  // A box without a screen can't be taken over: no Take over button and no live view, only the steps. The exception is when the AI itself asked for a takeover
  const canTakeOver = hasScreen(box) || !!request;
  const [busy, setBusy] = useState(false), [error, setError] = useState('');
  // The image being viewed large: tapping a step after the self-test recording expired shows that step's screenshot (test is the recording, media is the image)
  const [viewing, setViewing] = useState<{ test: string; media: string } | null>(null);
  const timeline = useBoxTimeline(box.id);
  // Reports from the sandbox tab (handovers) go to the box; reports from the draft tab go to the design (DesignUnitView). Both share the same report box, rounds and delivery status (ReviewThread)
  const reportTarget: ReportTarget = { kind: 'box', id: box.id };
  // Which round feedback is tied to: the version waiting for review; after feedback is sent and the AI is still changing things, that round still accepts additions (feedbackReviewId) and the input stays.
  // A version marked "Reviewed, approved" takes no feedback
  const feedbackReviewId = (passed ? '' : box.review?.id) || box.feedbackReviewId;
  const composer = useReportComposer({ token, target: reportTarget, draftKey: reportDraftKey(tenantId, box.id), reviewId: feedbackReviewId, guest,
    onSent: () => void Promise.allSettled([onReload(), timeline.reload()]) });
  // Review twin: on every handover it uses this version alongside you; the points it picked are in that version's AI round, apart from "your report" (lib/reviewTwin). Testers from a link sent out for testing don't get one
  const twinReviewId = box.review?.id || box.feedbackReviewId;
  const twin = useReviewTwin({ token, boxId: box.id, reviewId: twinReviewId, enabled: !tester, sendable: !!feedbackReviewId, guest,
    onSent: () => void Promise.allSettled([onReload(), timeline.reload()]) });
  const running = useBoxRunning(box.id, box.status === 'ready' || box.status === 'takeover');
  const [observedStarts, setObservedStarts] = useState<string[]>([]);
  useEffect(() => {
    const starts = running?.foreground?.filter((work) => work.running).map((work) => work.startedAt) || [];
    if (starts.length) setObservedStarts((old) => [...new Set([...old, ...starts])].slice(-200));
  }, [running]);
  const history = withSentReceipt(withSentReceipt(reportReceipts(timeline.messages), composer.receipt), twin.receipt);
  const rounds = reviewRounds(timeline.items, history, running, observedStarts, passed ? 'passed' : composer.hasReports || !!feedbackReviewId ? 'write' : undefined, twinReviewId)
    .map((round) => twin.open && round.kind === 'ai' && round.reviewId === twinReviewId ? { ...round, badge: twin.findings.length } : round);
  const act = async (fn: () => Promise<void>) => {
    if (busy) return; setBusy(true); setError('');
    try { await fn(); } catch (err) { setError(err instanceof Error ? err.message : t('reviewSaveFailed')); }
    finally { setBusy(false); }
  };
  const takeOver = () => act(async () => { const path = await takeOverPath(token, box.id, takeovers); if (path) navigate(path); });
  const changeOrientation = (orientation: ScreenOrientation) => act(async () => { await api.setBoxOrientation(token, box.id, orientation); await onReload(); });
  return <div className="flex h-full flex-col bg-background" data-testid="box-detail">
    <BoxPageBar title={boxTitle(box, box.id)} clientName={box.clientName} originUrl={box.originUrl} status={t(request ? 'boxesWaitingForYou' : waiting ? 'boxesTagReady' : passed ? 'boxesTagPassed' : 'boxesAiTesting')} onBack={reviewAccess() ? reviewBack() : () => navigate('/')} actions={<>
      {!guest && canTakeOver && !request && <Button variant="outline" size="sm" disabled={busy} onClick={() => void takeOver()} data-testid="box-page-takeover">{t('boxesTakeover')}</Button>}
      {!guest && <DropdownMenu>
        <DropdownMenuTrigger asChild><button type="button" aria-label={t('reviewMore')} className="flex size-11 items-center justify-center rounded-lg text-xl hover:bg-muted" data-testid="box-more">⋯</button></DropdownMenuTrigger>
        <DropdownMenuContent align="end" className="w-60" data-testid="box-more-menu">
          <DropdownMenuLabel className="px-3 pt-2 pb-1 text-xs font-normal text-muted-foreground">{t('screenThisBox')}</DropdownMenuLabel>
          {(['portrait', 'landscape'] as const).map((value) => {
            const current = (box.orientation || 'landscape') === value;
            return <DropdownMenuItem key={value} role="menuitemradio" aria-checked={current} className={menuItem} disabled={busy || box.status !== 'ready'} onSelect={() => { if (!current) void changeOrientation(value); }} data-testid={`box-orientation-${value}`}>
              {t(`screen_${value}`)}
              {current && <svg className="ml-auto size-4" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true"><path d="M20 6 9 17l-5-5" /></svg>}
            </DropdownMenuItem>;
          })}
          <DropdownMenuSeparator />
          {canTakeOver && <DropdownMenuItem className={menuItem} onSelect={() => navigate(boxScreenPath(box.id))} data-testid="box-watch-live">{t('reviewWatchLive')}</DropdownMenuItem>}
          <DropdownMenuSeparator />
          <DropdownMenuItem variant="destructive" className={menuItem} disabled={busy} onSelect={() => { if (window.confirm(t(stopConfirmKey(box.status)))) void act(async () => { await api.stopBox(token, box.id); navigate('/'); }); }} data-testid="box-close-sandbox">{t('boxesStop')}</DropdownMenuItem>
        </DropdownMenuContent>
      </DropdownMenu>}
    </>} />
    {/* 12px below this row (the content below starts 12px higher, so the resting distance is unchanged): when scrolling up there is a gap between content and this row, so it isn't cut off flush against it. */}
    {/* This row sits outside the scroll area: on desktop with a scrollbar the content below is narrowed and shifted left by half a scrollbar; this row and the content below both reserve the scrollbar space so their edges line up */}
    {units.length > 0 && <div className="shrink-0 overflow-hidden [scrollbar-gutter:stable]" data-testid="box-units"><div className="mx-auto flex w-full max-w-3xl px-4 pb-3 pt-3 sm:px-6">
      <ToggleGroup type="single" value={unit} onValueChange={(next) => { if (next) setUnitChoice(next as BoxUnit); }} className="w-full" aria-label={t('boxUnits')}>
        {units.map((value) => <ToggleGroupItem key={value} value={value} className="h-9 flex-1 justify-center text-[13px]" data-testid={`box-unit-${value}`}>{t(`boxUnit_${value}`)}</ToggleGroupItem>)}
      </ToggleGroup>
    </div></div>}
    {unit === 'draft' ? <DesignUnitView box={box} token={token} owner={tenantId} designs={designs.designs} failed={designs.failed} onRetry={() => void designs.reload()}
      topic={topic} onTopicChange={setTopic} />
    : <div className={`min-h-0 flex-1 overflow-y-auto${units.length ? ' [scrollbar-gutter:stable]' : ''}`} style={{ paddingBottom: 'var(--app-inset-bottom)' }}><div className={`mx-auto flex max-w-3xl flex-col gap-5 px-4 pb-4 sm:px-6 sm:pb-6 ${units.length ? 'pt-1 sm:pt-3' : 'pt-4 sm:pt-6'}`}>
      {error && <p role="alert" className="rounded-lg bg-destructive/10 p-3 text-sm text-destructive-text">{error}</p>}
      {tester && box.publish && <div className="flex items-center gap-3 rounded-xl bg-card p-3 shadow-[0_1px_4px_color-mix(in_oklab,var(--foreground)_18%,transparent)]" data-testid="tester-reward">
        {box.publish.rewardKind !== 'none' && <span className="min-w-0 flex-1 text-sm font-medium">{t(box.publish.rewardKind === 'points' ? 'testerRewardPoints' : 'testerRewardCash', { amount: box.publish.rewardAmount })}</span>}
        <span className={`text-xs text-muted-foreground${box.publish.rewardKind === 'none' ? ' flex-1' : ''}`}>{t('testerSlotsLeft', { count: box.publish.slotsLeft })}</span>
      </div>}
      {box.goal && <p className="text-sm text-muted-foreground">{box.goal}</p>}
      {(request || box.review) && <section className="rounded-xl bg-muted p-4" data-testid="box-review-message"><h2 className="mb-2 text-sm font-semibold">{t(request ? 'reviewNeedsYou' : 'reviewHandoff')}</h2><p className="whitespace-pre-wrap break-words text-sm leading-6">{request?.note || box.review?.what}</p></section>}
      {request ? <>
        <div className="relative mx-auto aspect-[390/650] max-h-[48dvh] w-full"><BoxLiveScreen boxId={box.id} token={token} live={box.status === 'ready' || box.status === 'takeover'} scale={1} fps={3} fit="content" className="h-full w-full rounded-xl" />
          {waking && <div className="absolute inset-0 flex items-center justify-center rounded-xl bg-background/85">{wakingCard}</div>}</div>
        <Button disabled={busy} onClick={() => void takeOver()} data-testid="box-main-takeover">{t('boxesTakeover')}</Button><p className="text-sm text-muted-foreground">{t('reviewTakeoverHint')}</p>
      </> : box.review ? <>
        {/* Frozen or waking (the box is still thawing; for a phone handover the phone is still coming back, or it is gone and control is provisioning a new one and reinstalling the handed-over app): say what we're waiting for first,
            and switch back to the handover view and Use it only once the needed part is awake (web handover: the box is awake; phone handover: the phone is reconnected and the app reopened).
            Only say it can't be restored when it really can't; control retries whenever the app checks in each minute, and the person can press Try again.
            Say nothing before control has answered (right after opening, a missing phone is usually about to be replaced). */}
        {waking ? wakingCard : <>
          {box.review?.shotUrl && (reviewTarget(box)
            ? <button type="button" onClick={() => navigate(boxUsePath(box.id))} aria-label={t('boxesUseAsUser')} className="mx-auto max-h-[48dvh]"><img src={box.review.shotUrl} alt="" className="max-h-[48dvh] max-w-full rounded-xl object-contain" /></button>
            : <img src={box.review.shotUrl} alt="" className="mx-auto max-h-[48dvh] max-w-full rounded-xl object-contain" />)}
          {box.review.screen && !hasScreen(box) && (!awake || awake.answered) && <div className="flex flex-col items-start gap-2 rounded-xl bg-amber-500/10 p-3" role="status" data-testid="review-screen-unavailable">
            <p className="text-sm text-amber-700">{t('reviewScreenUnavailable')}</p>
            {awake && <Button variant="outline" size="sm" onClick={awake.retry} data-testid="review-screen-retry">{t('reviewWakeRetry')}</Button>}
          </div>}
        </>}
        {(reviewTarget(box) || !guest) && <div className="flex gap-3">
          {reviewTarget(box) && <Button className="h-11 flex-1" onClick={() => navigate(boxUsePath(box.id))} data-testid="box-page-use">{t('boxesUseAsUser')}</Button>}
          {!guest && <Button variant="outline" className="h-11 flex-1" onClick={() => setPublishOpen(true)} data-testid="box-publish">{t('publishSendOut')}</Button>}
        </div>}
        {!guest && publishing.state?.publish && <button type="button" className="flex min-h-12 items-center gap-3 rounded-xl bg-card px-4 text-left shadow-[0_1px_4px_color-mix(in_oklab,var(--foreground)_18%,transparent)]" onClick={() => navigate(boxPublishPath(box.id))} data-testid="box-publish-row">
          <span className="min-w-0 flex-1 text-sm font-medium">{t('publishPageTitle')}</span>
          <span className="shrink-0 text-xs text-muted-foreground">{publishSummary(t, publishing.state.publish)}</span>
          <NextIcon className="size-4 shrink-0 text-muted-foreground" />
        </button>}
      </> : hasScreen(box) ? <div className="relative mx-auto" style={{ aspectRatio: liveAspect, width: `min(100%, calc(48dvh * ${liveAspect}))` }}><BoxLiveScreen boxId={box.id} token={token} live={box.status === 'ready' || box.status === 'takeover'} scale={1} fps={3} fit="content" onViewAspect={setLiveAspect} className="h-full w-full rounded-xl" />
        {waking && <div className="absolute inset-0 flex items-center justify-center rounded-xl bg-background/85">{wakingCard}</div>}</div> : waking ? wakingCard : null}
      <ReviewThread target={reportTarget} composer={composer} rounds={rounds} messages={timeline.messages} simpleLabels={history.length === 0} initialRoundId="ai-first"
        discardConfirm={t('reviewDiscardConfirm')} passedHint={guest ? t('reviewPassedFollow') : undefined}
        senders={guest ? undefined : tenantId} askName={guest && !deviceAccountToken()}
        sendLabel={tester ? t('testerSend') : undefined}
        sendHint={tester ? t(box.publish && box.publish.rewardKind !== 'none' ? 'testerSendHintReward' : 'testerSendHint')
          : box.review?.conversation ? t(sendWhereKey(box.review.conversation.client), { name: conversationApps[box.review.conversation.client]?.name || t('reportConversationAi') }) : undefined}
        dictation={{ token, context: () => ({ window: boxTitle(box, box.id), screen: boxScreen({ goal: box.goal }) }) }}
        secondaryAction={waiting && !tester && <Button variant="outline" className="h-11 flex-1" disabled={busy || composer.hasReports} onClick={() => void act(async () => { await api.finishReview(token, box.id, box.review?.id); reviewSettled(); await onReload(); })}>{t('boxesReviewDone')}</Button>}
        renderAiRound={(round) => {
          // The AI section starts with what the review twin picked on this round's version (a handover link covers its own version only), then
          // the AI's self-tests before handover (newest first); the commands, uploads and builds it ran aren't listed
          const sent = round.receipts[0];
          const tests = round.items.filter(isSelfTest).map(selfTestOf).reverse();
          return <div className="flex flex-col gap-6">
            {round.working && <p role="status" className="text-sm text-muted-foreground">{t('reviewAIWorking')}</p>}
            {round.reviewId && (round.reviewId === twinReviewId ? <TwinPicks twin={twin} boxId={box.id} receipt={sent} byOther={guest} />
              : !guest && <PastTwinPicks key={round.reviewId} token={token} boxId={box.id} reviewId={round.reviewId} receipt={sent} byOther={guest} />)}
            {tests.map((test) => <SelfTestView key={test.key} test={test}
              onOpenStep={(step) => { pushLayer(); setViewing({ test: test.key, media: mediaKey(test.key, step.index) }); }} />)}
            {tests.length === 0 && <p className="text-sm text-muted-foreground" data-testid="self-test-none">{t(round.working ? 'selfTestPending' : 'selfTestNone')}</p>}
          </div>;
        }} />
    </div></div>}
    {publishOpen && <PublishSheet box={box} token={token} current={openPublish} open onClose={() => setPublishOpen(false)} onPublished={() => void publishing.reload()} />}
    {viewing && <MediaViewer boxId={box.id} reviewId={feedbackReviewId} steps={timeline.mediaSteps.filter((step) => stepKey(step) === viewing.test)} start={viewing.media} testSet
      onClose={() => setViewing(null)} onExpired={() => void timeline.reload()} />}
  </div>;
}
