import { isReviewAccessToken, reviewDraftOwner } from '../lib/reviewAccess';
import { useEffect, useMemo, useRef, useState } from 'react';
import { hideFloatingButtons } from '../shell';
import { useTranslation } from '../i18n/react';
import { api, ApiError } from '../api/client';
import type { BoxSummary } from '../api/types';
import { Button } from '../shell';
import { BoxPageBar } from '../components/boxes/BoxPageBar';
import { ReportEditor } from '../shell';
import { ReviewControls } from '../shell';
import { ReviewTalkSwitch } from '../components/boxes/ReviewTalkSwitch';
import { useReviewTalk } from '../lib/reviewTalk';
import { useReviewLaser } from '../shell';
import { ScreenInputButtons, TakeoverBody } from '../components/takeover/TakeoverParts';
import { hasTouch } from '../lib/platform';
import { useTakeoverControls } from '../components/takeover/useTakeoverControls';
import { useTakeoverStore, takeOverPath, takeoverTokenFromUrl } from '../stores/takeoverStore';
import { useAuthStore } from '../stores/authStore';
import { boxTitle } from '../lib/boxStatus';
import { boxPath, navigate } from '../lib/router';
import { captureFrame, reportDraftKey, type ReportSource } from '../shell';
import type { ReviewSurface } from '../lib/reviewSurface';
import { claimReviewSurface, holdReviewSurface, releaseReviewSurface } from '../lib/reviewWarm';
import { reviewTarget } from '../lib/reviewTarget';
import { startReviewRecording, type ReviewRecorder, type ReviewRecordingStatus } from '../shell';
import { useStopInBackground } from '../shell';
import { reviewRecordingOptions } from '../lib/reviewTranscription';
import { logPageEvent } from '../lib/reviewPageLog';
import { reportError } from '../lib/clientLog';
import { dropSegments, joinSegments } from '../lib/reviewSegments';
import { currentPath, logReviewStop, stopReason, useReviewTrace } from '../lib/reviewTrace';
import { BoxWaking } from '../components/boxes/BoxWaking';
import { wakeErrorKey, wakeUntilAwake, type BoxAwake, type WakeTarget, type WakeWait } from '../lib/boxWake';

const PAGE_NOTICE_MS = 15_000;
const IDLE_STATUS: ReviewRecordingStatus = { seconds: 0, transcript: '', transcriptionError: false, hint: 'idle' };

// useWakeFirst: wakes the box before opening the product (web) or the takeover screen (phone, desktop app), and proceeds only once the part target needs is up
// (web: the box is awake; screen: the frozen phone is reconnected too and the iPhone has reopened the app):
// opening a frozen box directly only shows edge's "Waking this box" or an empty desktop, so people don't know what they're waiting for, keep reopening, and recording starts anyway;
// a phone frozen before its box would otherwise wait for the AI to touch it. "Waking" and the seconds waited appear only after half a second (an awake box just checks in,
// without a flash); if it can't be woken (out of credits, other errors) the waiting cell says why and offers Try again, with the raw error logged.
// Returns start(cancelled): wakes, resolves once awake, rejects if it can't wake (so the caller can tell not-awake apart from a later step failing).
function useWakeFirst(box: BoxSummary, token: string, target: WakeTarget) {
  const [wait, setWait] = useState<WakeWait | null>(null);
  const [error, setError] = useState('');
  const [attempt, setAttempt] = useState(0);
  const awake: BoxAwake = { wait, error, retry: () => { setError(''); setAttempt((value) => value + 1); } };
  const start = (cancelled: () => boolean) => {
    setError('');
    const started = Date.now();
    const slow = window.setTimeout(() => { if (!cancelled()) setWait((value) => value || { since: started, phase: 'box', phone: '', host: '' }); }, 500);
    return wakeUntilAwake(token, box.id, target, (value) => { if (!cancelled()) setWait({ ...value, since: Math.min(value.since, started) }); }, cancelled).catch((reason) => {
      if (!cancelled()) {
        if (!(reason instanceof ApiError && reason.status === 402)) reportError(`[review-wake] box=${box.id}: ${reason instanceof Error ? `${reason.name} ${reason.message}` : reason}`);
        setError(wakeErrorKey(reason));
      }
      throw reason;
    }).finally(() => { window.clearTimeout(slow); if (!cancelled()) setWait(null); });
  };
  return { awake, attempt, start };
}


// Web products: the app uses a native WebView, a regular browser an iframe, in the top half (reviewSurface), with the same three buttons below; recording starts on entry.
// The browser can't read the iframe's pixels: it records audio only, the product page draws screenshots and passes them over, and screen changes are captured with rrweb and played back as video in the box after sending.
function WebReview({ box, token, url, surface }: { box: BoxSummary; token: string; url: string; surface: ReviewSurface }) {
  const { t } = useTranslation();
  const memberTenantId = useAuthStore((s) => s.session?.user.tenantId || '');
  const tenantId = reviewDraftOwner(box.id) || memberTenantId;
  const stage = useRef<HTMLDivElement>(null);
  const recording = useRef<ReviewRecorder | null>(null);
  const [recorder, setRecorder] = useState<ReviewRecorder | null>(null);
  const [status, setStatus] = useState<ReviewRecordingStatus>(IDLE_STATUS);
  const [error, setError] = useState(''), [report, setReport] = useState<{ image: Blob; source: ReportSource } | null>(null);
  const [finishing, setFinishing] = useState<'save' | 'discard' | null>(null);
  // Length already recorded before going to the background: the next segment recorded on return continues the timer from here.
  const [beforeMs, setBeforeMs] = useState(0);
  const [pageMissing, setPageMissing] = useState(false);
  // The notice line below the product area, removed after PAGE_NOTICE_MS. reloaded: the product page was closed by the system and reloaded automatically; say so outside the view (the native WebView covers the stage)
  // so the reviewer doesn't just see the screen restart for no reason; noShot: the page can't be reached when taking a screenshot (external site, embedding disallowed), so nothing can be captured.
  const [notice, setNotice] = useState<{ kind: 'reloaded' | 'noShot' } | null>(null);
  // Wake the box before opening the product; the product opens and recording starts only once the box is awake (useWakeFirst). No need to wait for a phone attached to the box to reconnect.
  const { awake, attempt, start: wakeFirst } = useWakeFirst(box, token, 'web');
  const finishingRef = useRef(false);
  // Segmented recording can resume only after the product page is open and the first segment has started; pausing means the background segment is still saving, unsaved is a segment that failed to save and is saved again on finish.
  // away: between the go-to-background signal and returning to foreground. On Home, iOS sends appStateChange(false) first while the page is still visible,
  // and that segment saves quickly; starting a new segment without waiting for foreground would be stopped right away by visibilitychange(hidden), leaving an extra one-second recording.
  const opened = useRef(false), away = useRef(false);
  const pausing = useRef(false), resuming = useRef(false);
  // While circling a screenshot the product page is hidden (visible(false)) and its first frame can't be captured. If the app goes to the background and back meanwhile, the new segment waits until circling closes and the product page is visible again;
  // starting right away on foreground makes the native shell reply "Review view is hidden", leaving the screen stuck on "Can't open this product" with all three buttons unusable.
  const reporting = useRef(false);
  const unsaved = useRef<ReviewRecorder | null>(null);
  // saved: segments already saved into the report when this Use it session went to the background; saving: the background segment still saving (discard waits for it to finish, then drops everything).
  const saved = useRef<string[]>([]), saving = useRef<Promise<void> | null>(null);
  const draftKey = reportDraftKey(tenantId, box.id);
  // A member's token string changes when the host app renews it in the background (requests already use the current sign-in), and switching language replaces t:
  // with them in the dependencies below, each change would close the product, stop recording and start a new segment from 0:00.
  const latest = useRef({ token, t });
  latest.current = { token, t };
  // Box status is reloaded every 5 seconds: it's checked only at the moment the product opens, not in the dependencies (freezing and waking again shouldn't reopen the product page).
  const statusRef = useRef(box.status);
  statusRef.current = box.status;
  useReviewTrace(box, 'web', !!recorder);
  // When Use it closes other than by Finish or Discard, the reason is recorded (reviewTrace): mounted tells whether the view was torn down or a condition changed; depsNow is the conditions at close.
  // The mounted effect must come before the product-opening effect: React cleans up in order on unmount, so this one cleans up first and the product effect's cleanup can see the view is gone.
  const mounted = useRef(true);
  useEffect(() => { mounted.current = true; return () => { mounted.current = false; }; }, []);
  const depsNow = useRef<Record<string, unknown>>({});
  depsNow.current = { surface, box: box.id, review: box.review?.id, draftKey, url, attempt };
  useEffect(() => surface.watchPage?.(setPageMissing), [surface]);
  // The laser pointer draws inside the product page (reviewSurface's laser): the button appears only when the product page supports it.
  const [laserReady, setLaserReady] = useState(false);
  const [laserOn, setLaserOn] = useState(false);
  useEffect(() => surface.watchLaser((available) => { setLaserReady(available); if (!available) setLaserOn(false); }), [surface]);
  const toggleLaser = () => { const next = !laserOn; setLaserOn(next); surface.laser(next); };
  const talk = useReviewTalk(surface, recorder, laserOn || !!report);
  useEffect(() => surface.watchPageEvents?.((event) => {
    logPageEvent(event, box.id, box.review?.id, recording.current?.elapsed());
    if (event.kind === 'terminated') setNotice({ kind: 'reloaded' });
  }), [surface, box.id, box.review?.id]);
  useEffect(() => {
    if (!notice) return;
    const timer = window.setTimeout(() => setNotice(null), PAGE_NOTICE_MS);
    return () => window.clearTimeout(timer);
  }, [notice]);
  useEffect(() => {
    if (!stage.current) return;
    let cancelled = false;
    const startedWith = { ...depsNow.current };
    const element = stage.current;
    const { token } = latest.current;
    // Keep waking until awake: no room, timeouts and brief connection failures stay on this page and retry after a while; leaving the page (cancelled) stops it.
    // A product page already preloaded by the list or box page (box awake) is moved in directly without waiting to wake. Check-ins still happen so the box isn't frozen while in use.
    const warm = surface.preloaded(url) && (statusRef.current === 'ready' || statusRef.current === 'takeover');
    if (warm) void api.wakeBox(token, box.id, true).catch(() => {});
    let awake = warm;
    void (warm ? Promise.resolve() : wakeFirst(() => cancelled)).then(() => { awake = true; return cancelled ? undefined : surface.open(element, url); }).then(async () => {
      if (cancelled) return;
      const value = await startReviewRecording(talk.source(surface.source()), reviewRecordingOptions(token, draftKey, box.review?.id, box.name), setStatus);
      // The person left right as recording started (discarded, left the page): nothing has been recorded yet, so drop it without saving.
      if (cancelled) { await value.stop({ discard: true }); return; }
      recording.current = value; setRecorder(value); setError('');
      opened.current = true;
    }).catch((reason) => {
      if (cancelled) return;
      const { t } = latest.current;
      // Why it can't wake is already shown in the waiting cell (useWakeFirst); once awake, failures to open the product page or start recording are still shown in the line below.
      if (awake) setError(reason instanceof Error ? reason.message : t('reviewOpenFailed'));
    });
    return () => {
      cancelled = true;
      opened.current = false;
      // Leaving without Finish: still save this segment and join it with the segments saved on going to the background
      const current = recording.current;
      if (!finishingRef.current) logReviewStop(box, 'web', stopReason(mounted.current, startedWith, depsNow.current, currentPath()), current?.elapsed());
      if (current) { surface.beforeStop(); void current.stop().then(() => joinSegments(draftKey, [...saved.current, current.id], `box=${box.id}`)).catch(() => {}); }
      // Leaving: the app hides and keeps it, a browser closes it once the last batch is in (park in reviewSurface).
      surface.park();
    };
  }, [surface, box.id, box.review?.id, draftKey, url, attempt]);
  const end = async (options?: { discard?: boolean }) => {
    if (finishingRef.current) return;
    finishingRef.current = true;
    setFinishing(options?.discard ? 'discard' : 'save');
    try {
      surface.beforeStop();
      await saving.current;
      const take = [...saved.current, ...[unsaved.current, recording.current].flatMap((item) => item ? [item.id] : [])];
      if (unsaved.current) { await unsaved.current.stop(options); unsaved.current = null; }
      await recording.current?.stop(options);
      if (options?.discard) await dropSegments(draftKey, saved.current);
      else await joinSegments(draftKey, take, `box=${box.id}`);
      recording.current = null;
      setRecorder(null);
      // Hide before navigating: the app's native product page is on top and would flash over the box page otherwise
      surface.park();
      navigate(boxPath(box.id, ''));
    } catch (reason) {
      // The recording is still in the recorder, so pressing "Finish recording" again re-saves; the screen shows a plain message and the raw error is logged.
      reportError(`[review-save] finish failed box=${box.id}: ${reason instanceof Error ? `${reason.name} ${reason.message}` : reason}`);
      setError(t('reviewSaveFailed'));
      finishingRef.current = false;
      setFinishing(null);
    }
  };
  // App goes to the background: the system stops the mic, so save this segment first; the product page stays open, and on returning to foreground (resume) a new segment records,
  // with the person still on the same screen rather than having to re-enter and reload the product page.
  const resume = () => {
    if (!opened.current || away.current || reporting.current || recording.current || pausing.current || resuming.current || finishingRef.current || document.visibilityState === 'hidden') return;
    resuming.current = true;
    void startReviewRecording(talk.source(surface.source()), reviewRecordingOptions(latest.current.token, draftKey, box.review?.id, box.name), setStatus).then(async (value) => {
      if (!opened.current || finishingRef.current) { await value.stop({ discard: true }).catch(() => {}); return; }
      recording.current = value; setRecorder(value);
    }).catch((reason) => {
      reportError(`[review-resume] box=${box.id}: ${reason instanceof Error ? `${reason.name} ${reason.message}` : reason}`);
      if (opened.current) setError(latest.current.t('reviewOpenFailed'));
    }).finally(() => { resuming.current = false; });
  };
  const pause = () => {
    away.current = true;
    const current = recording.current;
    if (!current || pausing.current || finishingRef.current) return;
    logReviewStop(box, 'web', 'background', current.elapsed());
    pausing.current = true;
    recording.current = null;
    setRecorder(null);
    setBeforeMs((value) => value + current.elapsed() * 1000);
    setStatus((value) => ({ ...value, seconds: 0 }));
    surface.beforeStop();
    saving.current = current.stop({ background: true }).then(() => { saved.current.push(current.id); }, (reason) => {
      unsaved.current = current;
      reportError(`[review-save] background failed box=${box.id}: ${reason instanceof Error ? `${reason.name} ${reason.message}` : reason}`);
      setError(latest.current.t('reviewSaveFailed'));
    }).finally(() => { pausing.current = false; resume(); });
  };
  useStopInBackground(pause, () => { away.current = false; resume(); });
  const capture = async () => {
    if (!recorder) return;
    // If this page can't be reached it can't be captured: say so below the product area right away, with "Open in new tab", instead of waiting for the capture to time out
    if (pageMissing) { setNotice({ kind: 'noShot' }); return; }
    try {
      const image = await recorder.snapshot();
      reporting.current = true;
      await surface.visible(false);
      setReport({ image, source: { kind: 'session', label: t('reviewYourUse'), seconds: recorder.elapsed(), recordingId: recorder.id } });
    } catch { reporting.current = false; setError(t('reportCaptureFailed')); }
  };
  // Circling closed: once the product page is visible again, the segment stopped by going to the background while circling resumes as a new one (resume does nothing if it never stopped).
  const closeReport = () => {
    setReport(null);
    void surface.visible(true).catch(() => {}).then(() => { reporting.current = false; resume(); });
  };
  return <div className="relative flex h-full flex-col bg-background" style={{ paddingTop: 'var(--app-inset-top)' }}>
    <div ref={stage} className="relative min-h-0 flex-1 bg-muted" data-testid="review-native-stage">
      {(awake.wait || awake.error) && <div className="absolute inset-0 z-[1] flex bg-background" data-testid="review-waking"><BoxWaking awake={awake} frozen={false} className="m-auto" /></div>}
    </div>
    {/* Product page notices sit below the product area so the whole page stays visible and clickable; the can't-reach line appears only after pressing screenshot and goes away once reachable */}
    {notice?.kind === 'noShot' && pageMissing && <div role="status" className="flex items-center gap-3 border-t border-border bg-card px-3 py-2 text-xs leading-5" data-testid="review-page-missing">
      <p className="min-w-0 flex-1">{t('reviewPageNotConnected')}</p>
      <Button variant="outline" className="h-9 shrink-0 px-3 text-xs" onClick={() => window.open(url, '_blank', 'noopener')}>{t('reviewOpenInNewTab')}</Button>
    </div>}
    {notice?.kind === 'reloaded' && <p role="status" className="border-t border-border bg-card px-3 py-2 text-xs leading-5" data-testid="review-page-reloaded">{t('reviewPageReloaded')}</p>}
    {/* Waking and not yet recording: the line below says recording starts once awake, and the left button is "Leave" (nothing recorded, no need to discard). Hosts that don't understand waiting behave as before */}
    {/* Talking to the product puts the laser pointer away: while it is on, the product can't be operated */}
    {talk.shown && <ReviewTalkSwitch to={talk.to} listening={talk.listening} pick={(to) => { if (to === 'product' && laserOn) toggleLaser(); talk.pick(to); }} />}
    <ReviewControls className={talk.shown ? 'border-t-0' : undefined} recorder={recorder} stop={() => void end()} discard={() => void end({ discard: true })} report={() => void capture()} status={status} error={error} busy={finishing} beforeMs={beforeMs}
      laser={laserReady ? { on: laserOn, toggle: toggleLaser } : undefined} idleHint={t('reviewUseIdleHint')} waiting={!recorder && (awake.wait || awake.error) ? t('reviewWakeNotRecording') : undefined} />
    {report && <ReportEditor image={report.image} source={report.source} draftKey={draftKey} reviewId={box.review?.id} recorder={recorder} onClose={closeReport} />}
  </div>;
}

function ScreenReview({ box, token }: { box: BoxSummary; token: string }) {
  const { t } = useTranslation();
  const takeovers = useTakeoverStore((s) => s.takeovers);
  const memberTenantId = useAuthStore((s) => s.session?.user.tenantId || '');
  const tenantId = reviewDraftOwner(box.id) || memberTenantId;
  const [takeoverToken, setTakeoverToken] = useState(''), [error, setError] = useState('');
  // If takeover fails (e.g. offline), offer Retry: runs takeover again without leaving and re-entering
  const [attempt, setAttempt] = useState(0);
  // Same as WebReview: a renewed token doesn't retake over, or the screen would disconnect and reconnect.
  const latestToken = useRef(token);
  latestToken.current = token;
  // Wake the box before taking over (including the phone reconnecting and the iPhone reopening the app): the screen connection would wake a frozen box too, but waiting here lets us say clearly what we're waiting for.
  const { awake, attempt: wakeAttempt, start: wakeFirst } = useWakeFirst(box, token, 'screen');
  useEffect(() => {
    const token = latestToken.current;
    let cancelled = false, woke = false;
    void wakeFirst(() => cancelled).then(async () => {
      woke = true;
      if (cancelled) return;
      if (isReviewAccessToken(token)) { setTakeoverToken(token); return; }
      const path = await takeOverPath(token, box.id, takeovers);
      if (!cancelled && path) setTakeoverToken(takeoverTokenFromUrl(path)?.token || '');
    }).catch((reason) => {
      // Why it can't wake is already shown in the waiting cell (useWakeFirst)
      if (cancelled || !woke) return;
      // Plain message on screen: connection failure if unreachable, otherwise "Can't open this product"; the raw error is logged
      reportError(`[review-use] takeover failed box=${box.id}: ${reason instanceof Error ? `${reason.name} ${reason.message}` : reason}`);
      setError(reason instanceof ApiError && reason.status === 0 ? reason.message : t('reviewOpenFailed'));
    });
    return () => { cancelled = true; };
  }, [box.id, attempt, wakeAttempt]);
  // Failure mustn't be a dead end: back stays at the top (iOS has no hardware back button) and retry below; same layout as the wake-failure page
  if (error) return <div className="flex h-full flex-col bg-background"><BoxPageBar title={boxTitle(box, box.id)} originUrl={box.originUrl} onBack={() => navigate(boxPath(box.id, ''))} />
    <div role="alert" className="m-auto flex max-w-md flex-col items-center gap-2 p-6 text-center"><p className="text-sm">{error}</p><Button variant="outline" className="mt-2 h-11 px-5" onClick={() => { setError(''); setAttempt((n) => n + 1); }}>{t('retry')}</Button></div></div>;
  // Takeover hasn't returned yet: the row of buttons still shows below, and discarding goes straight back to the box page (recording hasn't started, nothing to drop).
  const preparing = <div className="flex h-full flex-col bg-background" style={{ paddingTop: 'var(--app-inset-top)' }}>
    <div className="flex min-h-0 flex-1" data-testid="review-waking">{(awake.wait || awake.error) && <BoxWaking awake={awake} frozen={false} className="m-auto" />}</div>
    <ReviewControls recorder={null} stop={() => {}} discard={() => navigate(boxPath(box.id, ''))} report={() => {}} status={IDLE_STATUS} error=""
      waiting={awake.wait || awake.error ? t('reviewWakeNotRecording') : undefined} /></div>;
  return takeoverToken ? <ActiveScreenReview box={box} token={token} takeoverToken={takeoverToken} /> : preparing;
}

function ActiveScreenReview({ box, token, takeoverToken }: { box: BoxSummary; token: string; takeoverToken: string }) {
  const { t } = useTranslation();
  const memberTenantId = useAuthStore((s) => s.session?.user.tenantId || '');
  const tenantId = reviewDraftOwner(box.id) || memberTenantId;
  const c = useTakeoverControls(box.id, takeoverToken);
  const recording = useRef<ReviewRecorder | null>(null);
  const mounted = useRef(true);
  const starting = useRef(false);
  const recordingUnavailable = useRef(false);
  const [recorder, setRecorder] = useState<ReviewRecorder | null>(null), [status, setStatus] = useState<ReviewRecordingStatus>(IDLE_STATUS);
  const [report, setReport] = useState<{ image: Blob; source: ReportSource } | null>(null), [error, setError] = useState('');
  const [finishing, setFinishing] = useState<'save' | 'discard' | null>(null);
  const [beforeMs, setBeforeMs] = useState(0);
  // Same as WebReview: on going to the background, save this segment first without handing back the takeover, and record a new segment on returning (resumeTick makes the effect below check again).
  const pausing = useRef(false), away = useRef(false);
  const unsaved = useRef<ReviewRecorder | null>(null);
  const saved = useRef<string[]>([]), saving = useRef<Promise<void> | null>(null);
  const [resumeTick, setResumeTick] = useState(0);
  const finishingRef = useRef(false);
  const draftKey = reportDraftKey(tenantId, box.id);
  useReviewTrace(box, 'screen', !!recorder);
  const frameElement = () => {
    const element = document.querySelector('[data-testid="review-screen-stage"] [data-testid="takeover-frame"]');
    if (element instanceof HTMLImageElement || element instanceof HTMLCanvasElement) return element;
    throw new Error('Screen not ready');
  };
  const frame = async () => captureFrame(frameElement());
  // The laser pointer covers the stream's frame: while on, fingers only draw and don't operate the screen, and it is overlaid on every recorded frame.
  const laser = useReviewLaser({ host: () => { try { return frameElement(); } catch { return null; } }, zIndex: 'calc(var(--z-overlay) - 1)' });
  useEffect(() => {
    if (c.session.status !== 'live' || recording.current || starting.current || recordingUnavailable.current || finishingRef.current || pausing.current || away.current || document.visibilityState === 'hidden') return;
    starting.current = true;
    void startReviewRecording({ snapshot: frame, frame: frameElement, overlay: laser.paint, events: async () => laser.drain() }, reviewRecordingOptions(token, draftKey, box.review?.id, box.name), setStatus).then((value) => {
      starting.current = false;
      // Discarded or left while recording was still starting: nothing recorded yet, so drop it without saving.
      if (!mounted.current || finishingRef.current) { void value.stop({ discard: true }).catch(() => {}); return; }
      recording.current = value; setRecorder(value); setError('');
    }).catch((reason) => {
      starting.current = false;
      if (!(reason instanceof Error && reason.message === 'Screen not ready')) recordingUnavailable.current = true;
      if (mounted.current && recordingUnavailable.current) setError(reason instanceof Error ? reason.message : String(reason));
    });
  }, [c.session.status, c.session.frameCount, box.id, token, draftKey, resumeTick]);
  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
      const current = recording.current;
      if (!finishingRef.current) logReviewStop(box, 'screen', stopReason(false, {}, {}, currentPath()), current?.elapsed());
      if (current) void current.stop().then(() => joinSegments(draftKey, [...saved.current, current.id], `box=${box.id}`)).catch(() => {});
    };
  }, []); // eslint-disable-line react-hooks/exhaustive-deps
  const end = async (options?: { discard?: boolean }) => {
    if (finishingRef.current) return;
    finishingRef.current = true;
    setFinishing(options?.discard ? 'discard' : 'save');
    try {
      await saving.current;
      const take = [...saved.current, ...[unsaved.current, recording.current].flatMap((item) => item ? [item.id] : [])];
      if (unsaved.current) { await unsaved.current.stop(options); unsaved.current = null; }
      await recording.current?.stop(options);
      if (options?.discard) await dropSegments(draftKey, saved.current);
      else await joinSegments(draftKey, take, `box=${box.id}`);
      recording.current = null;
      setRecorder(null);
      await c.session.returnToAi('');
      navigate(boxPath(box.id, ''));
    } catch (reason) {
      // Same as WebReview: plain message on screen, raw error logged; connection failure if unreachable.
      // Note: if it fails at hand-back the recording is already cleared, so "Finish recording" lights up again only after the screen reconnects and automatically starts the next segment
      reportError(`[review-save] screen finish failed box=${box.id}: ${reason instanceof Error ? `${reason.name} ${reason.message}` : reason}`);
      setError(reason instanceof ApiError && reason.status === 0 ? reason.message : t('reviewSaveFailed'));
      finishingRef.current = false;
      setFinishing(null);
    }
  };
  const pause = () => {
    away.current = true;
    const current = recording.current;
    if (!current || pausing.current || finishingRef.current) return;
    logReviewStop(box, 'screen', 'background', current.elapsed());
    pausing.current = true;
    recording.current = null;
    setRecorder(null);
    setBeforeMs((value) => value + current.elapsed() * 1000);
    setStatus((value) => ({ ...value, seconds: 0 }));
    saving.current = current.stop({ background: true }).then(() => { saved.current.push(current.id); }, (reason) => {
      unsaved.current = current;
      reportError(`[review-save] background failed box=${box.id}: ${reason instanceof Error ? `${reason.name} ${reason.message}` : reason}`);
      setError(t('reviewSaveFailed'));
    }).finally(() => { pausing.current = false; setResumeTick((value) => value + 1); });
  };
  useStopInBackground(pause, () => { away.current = false; setResumeTick((value) => value + 1); });
  const capture = async () => {
    if (!recorder) return;
    try { setReport({ image: await recorder.snapshot(), source: { kind: 'session', label: t('reviewYourUse'), seconds: recorder.elapsed(), recordingId: recorder.id } }); }
    catch { setError(t('reportCaptureFailed')); }
  };
  return <div className="flex h-full flex-col bg-background" style={{ paddingTop: 'var(--app-inset-top)' }}>
    <div className="min-h-0 flex-1" data-testid="review-screen-stage"><TakeoverBody c={c} embedded={false} showReturned={false} /></div>
    {/* On phones: the phone or computer in the box has its own keyboard and clipboard, so text copied on the person's phone goes in via the paste button.
        This row is always present (buttons disabled until connected), since popping in on connect would shift the screen */}
    {hasTouch && <div className="flex shrink-0 items-center justify-end gap-2 border-t border-border bg-card px-3 pt-2 pb-1" data-testid="review-screen-input"><ScreenInputButtons c={c} large /></div>}
    {/* With that row present, it joins the recording buttons below as one block, without an extra divider */}
    <ReviewControls className={hasTouch ? 'border-t-0' : undefined} recorder={recorder} stop={() => { laser.set(false); void end(); }} discard={() => { laser.set(false); void end({ discard: true }); }} report={() => void capture()} status={status} error={error} busy={finishing} beforeMs={beforeMs}
      laser={{ on: laser.on, toggle: laser.toggle }} idleHint={t('reviewUseIdleHint')} />
    {report && <ReportEditor image={report.image} source={report.source} draftKey={draftKey} reviewId={box.review?.id} recorder={recorder} onClose={() => setReport(null)} />}
  </div>;
}

export function ReviewUsePage({ box, token }: { box: BoxSummary; token: string }) {
  const { t } = useTranslation();
  // Open the product only once per review; reloading box data doesn't reopen it or interrupt recording. One already preloaded by the list or box page is used directly (reviewWarm).
  const surface = useMemo(() => claimReviewSurface(box), [box.id, box.review?.id]); // eslint-disable-line react-hooks/exhaustive-deps
  // Having the Use it page open counts as in use (list refreshes don't affect it); on leaving it is handed back (releaseReviewSurface).
  useEffect(() => {
    holdReviewSurface(surface);
    return () => releaseReviewSurface(surface);
  }, [surface]);
  useEffect(() => {
    // Floating launchers must not cover the recording controls or intercept screen input.
    return hideFloatingButtons();
  }, []);
  const target = reviewTarget(box);
  if (!target) return <div className="flex h-full flex-col bg-background"><BoxPageBar title={boxTitle(box, box.id)} originUrl={box.originUrl} onBack={() => navigate(boxPath(box.id, ''))} /><p className="m-auto max-w-md p-6 text-center" role="status">{box.review?.screen ? t('reviewScreenUnavailable') : t('reviewUnavailable')}</p></div>;
  if (target.kind === 'screen') return <ScreenReview box={box} token={token} />;
  return <WebReview box={box} token={token} url={target.url} surface={surface} />;
}
