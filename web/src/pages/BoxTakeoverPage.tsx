import { BoxDetailPage } from './BoxDetailPage';
import { ReviewUsePage } from './ReviewUsePage';
import { PublishPage, TesterRawPage } from './PublishPage';
import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type CSSProperties, type ReactNode, type RefObject } from 'react';
import { useTranslation } from '../i18n/react';
import { TakeoverView } from '../components/takeover/TakeoverView';
import { useTakeoverControls } from '../components/takeover/useTakeoverControls';
import { STATUS_LABEL_KEYS, TAKEOVER_BAR_HEIGHT, TakeoverActionButtons, TakeoverBody, TakeoverFullscreenBar, TakeoverRequestText } from '../components/takeover/TakeoverParts';
import { BoxLiveScreen } from '../components/boxes/BoxLiveScreen';
import { BoxPageBar } from '../components/boxes/BoxPageBar';
import { ConversationLine, ConversationPanel } from '../components/boxes/BoxConversation';
import { BoxComposer } from '../components/boxes/BoxComposer';
import { ImageLightbox } from '../components/boxes/ImageLightbox';
import { BoxMediaView } from '../components/boxes/BoxMediaView';
import { MediaViewer } from '../components/boxes/MediaViewer';
import { Button, iconRegistry } from '../shell';
import { useAuthStore } from '../stores/authStore';
import { takeOverPath, useTakeoverStore } from '../stores/takeoverStore';
import { boxMediaPath, boxPath, closeLayer, navigate, pushLayer } from '../lib/router';
import { hasTouch, isEmbedded, openExternal } from '../lib/platform';
import { useIsCompactLayout } from '../lib/layout';
import { useScreenFullscreen, type ScreenFullscreen } from '../lib/useFullscreen';
import { useBoxRunning } from '../lib/boxRunning';
import { useBoxTimeline } from '../lib/useBoxTimeline';
import { screenContext, timelineSteps } from '../lib/voice/polish';
import { createScreenTextReader } from '../lib/voice/screenText';
import { deviceRecognizer, frameImage } from '../lib/voice/screenTextDevice';
import { useBoxMedia } from '../lib/useBoxMedia';
import { mergeMediaSteps } from '../lib/boxMedia';
import { agentStateOf, aiWaitingForYou, asleep, boxTitle, lastActivityAt, sceneUrlOf, statusKey } from '../lib/boxStatus';
import { hasScreen, waitingKind } from '../lib/boxTabs';
import { BOX_REFRESH_MS, cachedBox, loadBoxes } from '../lib/boxListCache';
import { BoxStatusDot } from '../components/boxes/BoxStatusDot';
import { BoxWaking } from '../components/boxes/BoxWaking';
import { useBoxAwake, type BoxAwake } from '../lib/boxWake';
import { reviewWakeTarget } from '../lib/reviewTarget';
import { elapsedSeconds, formatElapsed } from '../lib/time';
import type { BoxSummary } from '../api/types';

const EnlargeIcon = iconRegistry['enlarge-topleft'];
const MinifyIcon = iconRegistry['minify-topleft'];
const ChevronIcon = iconRegistry['chevron-up'];
// Older app shells don't have these icon names: draw nothing
const ChatIcon: (typeof iconRegistry)['ai-chat'] = iconRegistry['ai-chat'] ?? (() => null);
const PhotoIcon: (typeof iconRegistry)['photo'] = iconRegistry.photo ?? (() => null);

interface Props {
  boxId: string;
  token: string;
  // URL is /box/:id/media: "Screenshots and recordings" covers the box page
  media?: boolean;
  view?: 'use' | 'screen' | 'publish';
  tester?: string;
}


// BoxTakeoverPage: the full page for a box: a title bar, the box screen, the conversation, and the input below it.
// Every box has the same layout and the screen area is always there: when nothing is open on the box screen, the screen area says so (showing the handover image if there is one, and a button if it can be used),
// rather than being removed, which would make the layout differ from other boxes and leave the conversation unable to collapse.
// Wide screens always split left/right: screen on the left, conversation (full timeline) and input on the right; expanded means screen only (conversation collapsed).
// Narrow screens go top to bottom: screen, conversation (one line when collapsed, the timeline when expanded), input. The screen can go fullscreen.
// Without a takeover token it's read-only watching and the agent keeps running; Take over in the title bar switches to an operable screen.
// A takeover link opened signed out or embedded in an MCP host shows only the takeover screen itself (TakeoverView).
export function BoxTakeoverPage({ boxId, token, media = false, view, tester }: Props) {
  const { t } = useTranslation();
  const session = useAuthStore((s) => s.session);

  if (!token && !session) {
    return (
      <div className="flex h-full items-center justify-center p-6 text-[13px] text-muted-foreground" data-testid="missing-token">
        {t('takeoverMissingToken')}
      </div>
    );
  }
  // A takeover link inside another page is only the takeover; everything else is the app, framed or not (an editor's browser panel, a review of this app).
  if (session && !(isEmbedded && token)) return <BoxPage boxId={boxId} token={token} sessionToken={session.token} media={media} view={view} tester={tester} />;
  return <TakeoverView boxId={boxId} token={token} embedded={isEmbedded} />;
}

// useBoxSummary: this box's data from the list; undefined means not read yet, null means not in the list (already stopped).
// Arriving from the list uses what the list just read (boxListCache), so "Use it" doesn't wait for another list read before navigating.
function useBoxSummary(boxId: string, sessionToken: string) {
  const tenantId = useAuthStore((s) => s.session?.user.tenantId || '');
  const [box, setBox] = useState<BoxSummary | null | undefined>(() => cachedBox(tenantId, boxId));
  const load = useCallback(async () => {
    try {
      const list = await loadBoxes(sessionToken, tenantId);
      setBox(list.find((b) => b.id === boxId) || null);
    } catch {
      // read again next round
    }
  }, [boxId, sessionToken, tenantId]);
  useEffect(() => {
    void load();
    const id = setInterval(() => void load(), BOX_REFRESH_MS);
    return () => clearInterval(id);
  }, [load]);
  return { box, reload: load };
}

// watchStatus: the title bar status while watching: says so plainly when the box is gone or the machine is unhealthy, otherwise whether the screen is connected.
// When control provides the AI status, "Frozen" isn't shown: the dot line already says whether the AI is there, and freezing is only a cost-saving mechanism.
function watchStatus(box: BoxSummary | null | undefined, screenState: 'connecting' | 'live' | 'off', t: (key: string) => string): string {
  if (box === null) return t('takeoverStatusGone');
  const agent = box ? agentStateOf(box) : '';
  const machine = box && box.status !== 'takeover' && !agent ? statusKey(box.status) : '';
  if (machine) return t(machine);
  // A box with no screen must not say "live screen": that line would be the only description, and it would be false.
  if (box && !hasScreen(box)) return t('watchNoScreen');
  // A frozen box has no stream to connect to, so don't say "connecting"
  if (asleep(box?.status)) return '';
  return screenState === 'live' ? t('watchReadOnly') : t('boxesConnecting');
}

// WatchStatusLine: the title bar's second line: whether this box is alive or stopped (dot), whether the screen is there, and how long since the last action.
function WatchStatusLine({ box, screenState }: { box: BoxSummary | null | undefined; screenState: 'connecting' | 'live' | 'off' }) {
  const { t } = useTranslation();
  const takeovers = useTakeoverStore((s) => s.takeovers);
  const [now, setNow] = useState(Date.now());
  useEffect(() => {
    const id = setInterval(() => setNow(Date.now()), 10000);
    return () => clearInterval(id);
  }, []);
  const since = box ? lastActivityAt(box) : '';
  const text = watchStatus(box, screenState, t);
  const aiWaiting = box ? aiWaitingForYou(box.id, takeovers) : false;
  return (
    <>
      {box && <><BoxStatusDot status={box.status} agent={agentStateOf(box)} aiWaiting={aiWaiting} waiting={waitingKind(box)} />{text && ' · '}</>}
      {text}
      {since && ` · ${t('boxesLastActivity', { elapsed: formatElapsed(elapsedSeconds(since, now), t) })}`}
    </>
  );
}

// "Screenshots and recordings" covers the box page: the box page stays in place (not remounted, so a takeover connection isn't dropped), and while covered it can't be clicked and screen readers skip it.
// Closing goes back one history entry (arriving from the box page or a card, as the back button does); opening this URL directly has no previous entry, so it switches to the box page.
function BoxPage({ boxId, token, sessionToken, media, view, tester }: { boxId: string; token: string; sessionToken: string; media: boolean; view?: 'use' | 'screen' | 'publish'; tester?: string }) {
  const { box, reload } = useBoxSummary(boxId, sessionToken);
  const closeMedia = useCallback(() => {
    if (!closeLayer()) navigate(boxPath(boxId, token), { replace: true });
  }, [boxId, token]);
  // Any page with this box open (box page, Use it, watching, takeover, screenshots and recordings) counts as in use: a frozen box is woken (its phone comes back too) and an awake one checks in every minute,
  // so control doesn't freeze it while someone has it open. Boxes not in the list (already stopped) aren't woken.
  // The box page and Use it open the handover (a web handover can open once the box is awake); watching, takeover and the screenshots overlay open the box screen and also wait for the phone to reconnect.
  const detail = view !== 'screen' && !token && !media;
  const awake = useBoxAwake(box === null || view === 'publish' ? '' : boxId, sessionToken, box && detail ? reviewWakeTarget(box) : 'screen', asleep(box?.status), reload, box?.status === 'archived');
  if (view === 'use' && box) return <ReviewUsePage box={box} token={sessionToken} />;
  // Published tests and one tester's raw report sit in the box page's place, without waking the box (viewing results doesn't need it running)
  if (view === 'publish' && box) return tester ? <TesterRawPage box={box} token={sessionToken} testerId={tester} /> : <PublishPage box={box} token={sessionToken} />;
  if (detail && box) return <BoxDetailPage box={box} token={sessionToken} onReload={reload} awake={awake} />;
  return (
    <>
      <div className="h-full w-full" inert={media} aria-hidden={media || undefined}>
        {token
          ? <TakeoverModePage boxId={boxId} token={token} box={box} sessionToken={sessionToken} />
          : <WatchModePage boxId={boxId} box={box} sessionToken={sessionToken} awake={awake} />}
      </div>
      {media && <BoxMediaView boxId={boxId} box={box} onClose={closeMedia} />}
    </>
  );
}

// MediaButton: the title bar button that opens "Screenshots and recordings". Wide screens show icon plus text (step count), phones only the icon.
// Shown for boxes with a screen (so the page can explain itself even before anything is recorded), and for boxes without a screen that recorded before.
function MediaButton({ boxId, token, box }: { boxId: string; token: string; box: BoxSummary | null | undefined }) {
  const { t } = useTranslation();
  const compact = useIsCompactLayout();
  if (!box) return null;
  const count = box.mediaCount ?? 0;
  if (count === 0 && !hasScreen(box)) return null;
  const label = count > 0 ? t('mediaOpenCount', { n: count }) : t('mediaTitle');
  return (
    <Button
      variant="ghost"
      size={compact ? 'icon-lg' : 'lg'}
      className={compact ? 'touch-input:size-11' : undefined}
      aria-label={label}
      title={label}
      onClick={() => pushLayer(boxMediaPath(boxId, token))}
      data-testid="box-page-media"
    >
      <PhotoIcon className="size-5" />
      {!compact && label}
    </Button>
  );
}

function FullscreenButton({ fullscreen }: { fullscreen: ScreenFullscreen }) {
  const { t } = useTranslation();
  return (
    <Button
      variant="ghost"
      size="icon-lg"
      className="touch-input:size-11"
      aria-label={fullscreen.active ? t('takeoverExitFullscreen') : t('takeoverFullscreen')}
      title={fullscreen.active ? t('takeoverExitFullscreen') : t('takeoverFullscreen')}
      onClick={fullscreen.toggle}
      data-testid="fullscreen-toggle"
    >{fullscreen.active ? <MinifyIcon className="size-5" /> : <EnlargeIcon className="size-5" />}</Button>
  );
}

function WatchModePage({ boxId, box, sessionToken, awake }: { boxId: string; box: BoxSummary | null | undefined; sessionToken: string; awake: BoxAwake }) {
  const { t } = useTranslation();
  const takeovers = useTakeoverStore((s) => s.takeovers);
  const [busy, setBusy] = useState(false);
  const [screenState, setScreenState] = useState<'connecting' | 'live' | 'off'>('off');
  const [aspect, setAspect] = useState<number | null>(null);
  const screenRef = useRef<HTMLDivElement>(null);
  const fullscreen = useScreenFullscreen(screenRef);
  // Whether this box's virtual screen has anything to see. If not, the screen area shows an explanation and doesn't connect the stream (it would just be black).
  const screen = !!box && hasScreen(box);
  // Frozen, waking (including the phone still coming back) or failed to wake: the screen area gets an overlay describing the situation
  const waking = !!box && (asleep(box.status) || !!awake.wait || !!awake.error);
  // With nothing on screen there's nothing to take over and pressing it would only show black; an ongoing takeover still gets it so it can be handed back.
  const canTakeOver = !!box && box.status !== 'stopping' && box.status !== 'terminated' && box.status !== 'interrupted'
    && (screen || box.status === 'takeover');

  const takeOver = async () => {
    setBusy(true);
    try {
      const path = await takeOverPath(sessionToken, boxId, takeovers);
      if (path) navigate(path);
    } finally {
      setBusy(false);
    }
  };

  const renderBar = (layoutActions: ReactNode) => (
    <>
      <BoxPageBar
        title={boxTitle(box, boxId)}
        clientName={box?.clientName}
        originUrl={box?.originUrl}
        actionSize="lg"
        status={<WatchStatusLine box={box} screenState={screenState} />}
        onBack={() => navigate('/')}
        actions={(
          <>
            {/* Tool icons first, action buttons after, side by side: fullscreen shouldn't sit between "Use it" and "Take over". */}
            {layoutActions}
            <MediaButton boxId={boxId} token="" box={box} />
            {screen && <FullscreenButton fullscreen={fullscreen} />}
            {box && sceneUrlOf(box) && (
              <Button variant="outline" size="lg" onClick={() => openExternal(sceneUrlOf(box))} data-testid="box-page-use">
                {t('boxesUseAsUser')}
              </Button>
            )}
            {canTakeOver && (
              <Button
                size="lg"
                className={'relative after:absolute after:inset-x-0 after:-inset-y-1 after:content-[""]'}
                disabled={busy}
                onClick={() => void takeOver()}
                data-testid="box-page-takeover"
              >
                {t('boxesTakeover')}
              </Button>
            )}
          </>
        )}
      />
      {/* The purpose the agent wrote when opening the box: on arrival you see at a glance what this box is for and what counts as done. */}
      {box?.goal && <BoxGoal goal={box.goal} />}
    </>
  );

  return (
    <BoxPageLayout boxId={boxId} sessionToken={sessionToken} box={box} agentName={box?.clientName} renderBar={renderBar} screenRef={screenRef} fullscreen={fullscreen} contentAspect={screen ? aspect : null}>
      <div className="relative h-full w-full" data-testid="box-watch">
        {box && !screen && !waking && <EmptyScreen box={box} />}
        {screen && <BoxLiveScreen
          boxId={boxId}
          token={sessionToken}
          live={box?.status === 'ready' || box?.status === 'takeover'}
          scale={1}
          fps={3}
          fit="content"
          rotateToFit={fullscreen.active}
          className="h-full w-full"
          poster={box?.status === 'frozen' ? box.posterUrl : undefined}
          onStateChange={setScreenState}
          onViewAspect={setAspect}
        />}
        {/* Having this page open on a frozen box wakes it (BoxPage's useBoxAwake): the last frame before freezing, if any, is dimmed behind so it's clear which screen is paused,
            with what we're waiting for and for how many seconds on top; once awake (and the phone reconnected) the screen connects by itself, nothing to press. */}
        {box && waking && (
          <div className={`absolute inset-0 flex items-center justify-center p-6 ${box.posterUrl ? 'bg-background/60' : 'bg-background/85'}`} data-testid="watch-overlay">
            <BoxWaking awake={awake} frozen={asleep(box.status)} className="max-w-md rounded-[10px] bg-card shadow-[var(--shadow-l)]" />
          </div>
        )}
        {box === null && (
          <div className="absolute inset-0 flex items-center justify-center bg-background/85 p-6" data-testid="watch-overlay">
            <div className="flex max-w-md flex-col gap-3 rounded-[10px] bg-card p-6 shadow-[var(--shadow-l)]">
              <div className="text-[15px] font-semibold">{t('takeoverStatusGone')}</div>
              <div className="flex justify-end gap-2">
                <Button variant="outline" onClick={() => navigate('/')}>{t('backToList')}</Button>
              </div>
            </div>
          </div>
        )}
      </div>
    </BoxPageLayout>
  );
}

function TakeoverModePage({ boxId, token, box, sessionToken }: { boxId: string; token: string; box: BoxSummary | null | undefined; sessionToken: string }) {
  const { t } = useTranslation();
  const c = useTakeoverControls(boxId, token);
  const [aspect, setAspect] = useState<number | null>(null);
  const screenRef = useRef<HTMLDivElement>(null);
  const fullscreen = useScreenFullscreen(screenRef);
  const compact = useIsCompactLayout();

  // On phones, taking over goes fullscreen right away: all controls are in the top bar (minimize, keyboard, hand back), and minimizing returns to the normal box page
  const { enter: enterFullscreen } = fullscreen;
  useEffect(() => {
    if (compact && hasTouch) enterFullscreen();
  // Only go fullscreen automatically at the moment takeover starts; once the person minimizes, don't pull it back
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  // After handing back you're still in this box: switch back to read-only watching (replace, so the back button doesn't return to the now-invalid takeover link)
  const returned = c.session.status === 'returned';
  useEffect(() => {
    if (returned) navigate(boxPath(boxId, ''), { replace: true });
  }, [returned, boxId]);

  const renderBar = (layoutActions: ReactNode) => (
    <BoxPageBar
      title={boxTitle(box, boxId)}
      clientName={box?.clientName}
      originUrl={box?.originUrl}
      actionSize="lg"
      status={c.openTakeover ? <TakeoverRequestText c={c} /> : t(STATUS_LABEL_KEYS[c.session.status])}
      onBack={() => navigate(boxPath(boxId, ''))}
      actions={(
        <>
          {layoutActions}
          <MediaButton boxId={boxId} token={token} box={box} />
          <FullscreenButton fullscreen={fullscreen} />
          {/* In in-app fullscreen the keyboard and hand-back sit in the top bar, so they aren't repeated here (covered buttons shouldn't remain) */}
          {!(fullscreen.active && !fullscreen.native) && <TakeoverActionButtons c={c} large />}
        </>
      )}
    />
  );

  return (
    <BoxPageLayout
      boxId={boxId}
      sessionToken={sessionToken}
      box={box}
      agentName={box?.clientName}
      renderBar={renderBar}
      screenRef={screenRef}
      fullscreen={fullscreen}
      fullscreenBar={<TakeoverFullscreenBar c={c} onExitFullscreen={fullscreen.toggle} />}
      contentAspect={aspect}
    >
      <TakeoverBody c={c} embedded={false} onBackToList={() => navigate('/')} onViewAspect={setAspect} rotateToFit={fullscreen.active} showReturned={false} />
      {/* Nothing is open on the box screen: the stream is black, so say so instead of leaving people to wonder whether it's broken */}
      {box && !hasScreen(box) && c.session.status === 'live' && (
        <div className="absolute inset-0 flex items-center justify-center bg-background/85 p-6" data-testid="takeover-empty">
          <EmptyScreenCard box={box} title={t('takeoverScreenEmpty')} withUse />
        </div>
      )}
    </BoxPageLayout>
  );
}

// BoxGoal: the purpose the agent wrote when opening the box. One line if it fits; otherwise one line with an arrow, tap to expand the full text and again to collapse.
function BoxGoal({ goal }: { goal: string }) {
  const { t } = useTranslation();
  const [open, setOpen] = useState(false);
  const [clipped, setClipped] = useState(false);
  const textRef = useRef<HTMLSpanElement>(null);
  useLayoutEffect(() => {
    const el = textRef.current;
    if (!el || open) return;
    const measure = () => setClipped(el.scrollWidth > el.clientWidth + 1);
    measure();
    if (typeof ResizeObserver === 'undefined') return;
    const observer = new ResizeObserver(measure);
    observer.observe(el);
    return () => observer.disconnect();
  }, [goal, open]);
  const expandable = clipped || open;
  return (
    <button
      type="button"
      disabled={!expandable}
      onClick={() => setOpen((v) => !v)}
      aria-expanded={expandable ? open : undefined}
      title={expandable ? t(open ? 'goalCollapse' : 'goalExpand') : undefined}
      className="flex w-full shrink-0 items-start gap-2 border-b border-border bg-card px-4 py-[6px] text-left text-[12px] leading-[18px] text-muted-foreground disabled:cursor-default touch-input:min-h-11 touch-input:py-3 enabled:[@media(hover:hover)]:hover:bg-muted/60"
      data-testid="box-page-goal"
      data-expanded={open}
    >
      <span ref={textRef} className={`min-w-0 flex-1 ${open ? 'whitespace-pre-wrap break-words' : 'truncate'}`}>{goal}</span>
      {expandable && <ChevronIcon className={`size-[18px] shrink-0 text-foreground/60 ${open ? '' : 'rotate-180'}`} aria-hidden />}
    </button>
  );
}

// EmptyScreenCard: explanation when nothing is open on the box screen: why, and whether what the AI made can be used directly on your side.
// While watching, the title bar already has "Use it", so there's no extra button here; while taking over the title bar doesn't, so this card provides it (withUse).
function EmptyScreenCard({ box, title, withUse = false }: { box: BoxSummary; title: string; withUse?: boolean }) {
  const { t } = useTranslation();
  const url = sceneUrlOf(box);
  return (
    <div className="flex max-w-sm flex-col gap-2 rounded-[10px] bg-card p-5 shadow-[var(--shadow-l)]" data-testid="screen-empty-card">
      <div className="text-[15px] font-semibold">{title}</div>
      <div className="text-[13px] text-muted-foreground">{t(url ? 'screenEmptyWeb' : 'screenEmptyCommands')}</div>
      {url && withUse && (
        <div className="mt-1 flex justify-end">
          <Button size="lg" onClick={() => openExternal(url)} data-testid="screen-empty-use">{t('boxesUseAsUser')}</Button>
        </div>
      )}
    </div>
  );
}

// EmptyScreen: nothing open on the box screen while watching. If the AI took a picture at handover, show that (what was made is what people come to see),
// without extra text; otherwise an explanation card. Light gray background instead of stage black, so it clearly isn't a blacked-out screen.
function EmptyScreen({ box }: { box: BoxSummary }) {
  const { t } = useTranslation();
  const shot = box.review?.shotUrl;
  if (!shot) {
    return (
      <div className="flex h-full w-full items-center justify-center bg-muted p-6" data-testid="screen-empty">
        <EmptyScreenCard box={box} title={t('screenEmptyTitle')} />
      </div>
    );
  }
  return (
    <div className="relative h-full w-full bg-muted" data-testid="screen-empty">
      <img src={shot} alt="" className="absolute inset-0 h-full w-full object-contain" data-testid="screen-empty-shot" />
    </div>
  );
}

interface LayoutProps {
  boxId: string;
  sessionToken: string;
  // Context for voice AI polish: box name and goal
  box?: BoxSummary | null;
  agentName?: string;
  // Title bar; layoutActions are the layout's own buttons (wide screen "Expand screen / Show conversation"), placed first
  renderBar: (layoutActions: ReactNode) => ReactNode;
  screenRef: RefObject<HTMLDivElement | null>;
  fullscreen: ScreenFullscreen;
  // Control bar pinned at the top during in-app fullscreen (covering the window); when present, no separate exit-fullscreen button
  fullscreenBar?: ReactNode;
  // Aspect ratio of the projected area; on narrow screens with the timeline expanded, the projection takes only the height it needs and the rest goes to the timeline
  contentAspect: number | null;
  children: ReactNode;
}

// The screen cell is always the first child in the same position, so collapsing, expanding and toggling fullscreen don't reconnect.
function BoxPageLayout({ boxId, sessionToken, box, agentName, renderBar, screenRef, fullscreen, fullscreenBar, contentAspect, children }: LayoutProps) {
  const { t } = useTranslation();
  const running = useBoxRunning(boxId);
  const { items, reload, mediaSteps } = useBoxTimeline(boxId);
  // The box name, goal and recent steps at the moment voice stops, plus text recognized from the takeover screen's screenshot (context for AI polish):
  // the current frame is recognized when the mic is pressed and again on stop if the screen changed (lib/voice/screenText.ts); the web version has no local OCR and skips it
  const polishSource = useRef({ box, items });
  polishSource.current = { box, items };
  const screenText = useMemo(() => createScreenTextReader({ frame: () => frameImage(screenRef.current), recognize: deviceRecognizer() }), [screenRef]);
  const polishContext = useCallback(async () => {
    const seen = await screenText.read();
    return {
      window: boxTitle(polishSource.current.box, boxId),
      screen: screenContext({ goal: polishSource.current.box?.goal, steps: timelineSteps(polishSource.current.items), seen }),
    };
  }, [boxId, screenText]);
  const compact = useIsCompactLayout();
  // Narrow screens: that line expands into the timeline; wide screens: expanded means screen only (conversation collapsed)
  const [timelineOpen, setTimelineOpen] = useState(false);
  const [screenOnly, setScreenOnly] = useState(false);
  const [viewing, setViewing] = useState<string | null>(null);
  // Viewing a message's image is an overlay like viewing a recording: the back button closes this layer first rather than leaving the live screen;
  // × and Esc go back one entry and the real close happens in popstate, so a double press can't go back two entries
  const closingImage = useRef(false);
  const openImage = (url: string) => {
    closingImage.current = false;
    pushLayer();
    setViewing(url);
  };
  const closeImage = () => {
    if (closingImage.current) return;
    closingImage.current = true;
    if (!closeLayer()) setViewing(null);
  };
  useEffect(() => {
    if (!viewing) return;
    const onPop = () => setViewing(null);
    window.addEventListener('popstate', onPop);
    return () => window.removeEventListener('popstate', onPop);
  }, [viewing]);
  // The recording or screenshot opened from the timeline (mediaKey). Previous/next span the whole box, so a full copy is read when it opens
  const [mediaOpen, setMediaOpen] = useState<string | null>(null);
  const fetchedMedia = useBoxMedia(boxId, !!mediaOpen);
  const viewerSteps = useMemo(() => mergeMediaSteps(mediaSteps, fetchedMedia.steps), [mediaSteps, fetchedMedia.steps]);
  const stacked = compact && timelineOpen;
  const covering = fullscreen.active && !fullscreen.native;
  const [exitShown, setExitShown] = useState(true);

  // On mouse devices, in fullscreen, fade out "Exit fullscreen" after 2 seconds without mouse movement so it doesn't cover the screen's top-right corner.
  useEffect(() => {
    if (!fullscreen.active) return;
    setExitShown(true);
    const el = screenRef.current;
    if (!el || !window.matchMedia('(hover: hover) and (pointer: fine)').matches) return;
    let timer = setTimeout(() => setExitShown(false), 2000);
    const onMove = () => {
      setExitShown(true);
      clearTimeout(timer);
      timer = setTimeout(() => setExitShown(false), 2000);
    };
    el.addEventListener('mousemove', onMove);
    return () => {
      clearTimeout(timer);
      el.removeEventListener('mousemove', onMove);
    };
  }, [fullscreen.active, screenRef]);

  const conversationClass = !compact
    ? screenOnly ? 'hidden' : 'flex w-[25rem] shrink-0 flex-col border-l border-border bg-card'
    : stacked
      ? 'flex min-h-0 flex-1 flex-col border-t border-border bg-card'
      : 'flex shrink-0 flex-col';
  const screenClass = covering
    ? 'fixed inset-0 bg-[var(--stage-background)]'
    : `relative min-h-0 min-w-0 bg-[var(--stage-background)] ${stacked ? 'shrink-0' : 'flex-1'}`;
  const barShown = covering && !!fullscreenBar;
  const screenStyle: CSSProperties | undefined = covering
    ? barShown
      ? { zIndex: 'var(--z-overlay)', paddingTop: TAKEOVER_BAR_HEIGHT, paddingBottom: 'var(--app-inset-bottom)' }
      : { zIndex: 'var(--z-overlay)' }
    : stacked
      ? { height: contentAspect ? `min(44%, ${(100 / contentAspect).toFixed(2)}vw)` : '44%' }
      : undefined;

  const screenToggle = !compact && (
    <Button
      variant="ghost"
      size="icon-lg"
      className={`touch-input:size-11 ${screenOnly ? '' : 'bg-primary-soft text-primary [@media(hover:hover)]:hover:bg-primary-soft'}`}
      aria-label={screenOnly ? t('conversationShow') : t('screenExpand')}
      title={screenOnly ? t('conversationShow') : t('screenExpand')}
      onClick={() => setScreenOnly((v) => !v)}
      data-testid="screen-only-toggle"
    >
      <ChatIcon className="size-5" />
    </Button>
  );

  return (
    <div
      className="flex h-full min-h-0 w-full flex-col bg-background"
      data-testid="box-page"
      data-expanded={compact ? timelineOpen : screenOnly}
    >
      {renderBar(screenToggle)}
      <div className={`flex min-h-0 flex-1 ${compact ? 'flex-col' : 'flex-row'}`}>
        <div
          ref={screenRef}
          className={screenClass}
          style={screenStyle}
          data-testid="box-screen-area"
          data-fullscreen={fullscreen.active || undefined}
          data-no-sidebar-swipe={covering || undefined}
        >
          {barShown && fullscreenBar}
          {children}
          {fullscreen.active && !barShown && (
            <button
              type="button"
              onClick={fullscreen.toggle}
              className={`absolute right-3 flex size-11 items-center justify-center rounded-full bg-black/80 text-white transition-opacity focus-visible:pointer-events-auto focus-visible:opacity-100 ${exitShown ? 'opacity-100' : 'pointer-events-none opacity-0'}`}
              style={{ top: 'calc(12px + var(--app-inset-top))' }}
              aria-label={t('takeoverExitFullscreen')}
              title={t('takeoverExitFullscreen')}
              data-testid="fullscreen-exit"
            >
              <MinifyIcon className="size-5" />
            </button>
          )}
        </div>
        <div className={conversationClass} data-testid="box-conversation">
          {compact && !timelineOpen ? (
            <ConversationLine key="line" running={running} latest={items[items.length - 1] ?? null} onExpand={() => setTimelineOpen(true)} />
          ) : (
            <ConversationPanel
              key="panel"
              items={items}
              running={running}
              agentName={agentName}
              visible={compact || !screenOnly}
              onCollapse={compact ? () => setTimelineOpen(false) : undefined}
              onOpenImage={openImage}
              onOpenMedia={(key) => {
                pushLayer();
                setMediaOpen(key);
              }}
            />
          )}
          <BoxComposer key="composer" boxId={boxId} sessionToken={sessionToken} onSent={() => void reload()} polishContext={polishContext} polishStart={screenText.start} />
        </div>
      </div>
      {viewing && <ImageLightbox url={viewing} onClose={closeImage} />}
      {mediaOpen && <MediaViewer steps={viewerSteps} start={mediaOpen} onClose={() => setMediaOpen(null)} onExpired={() => void fetchedMedia.reload()} />}
    </div>
  );
}
