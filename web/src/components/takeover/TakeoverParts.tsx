import { useEffect, useRef, useState, type ReactNode } from 'react';
import { useTranslation } from '../../i18n/react';
import { Button, iconRegistry } from '../../shell';
import { TakeoverStage } from './TakeoverStage';
import type { ConnectPhase, SessionStatus } from '../../lib/useTakeoverSession';
import { hasTouch, isElectron } from '../../lib/platform';
import { useIsCompactLayout } from '../../lib/layout';
import type { TakeoverControls } from './useTakeoverControls';
import LockIcon from '../../assets/icon_lock_keyboard_24.svg?react';

const MinifyIcon = iconRegistry['minify-topleft'];
// Older app versions don't have these icon names: draw nothing
const KeyboardIcon: (typeof iconRegistry)['keyboard-outline'] = iconRegistry['keyboard-outline'] ?? (() => null);
const PasteIcon: (typeof iconRegistry)['clipboard'] = iconRegistry['clipboard'] ?? (() => null);

const PHASE_LABEL_KEYS: Record<ConnectPhase, string> = {
  dialing: 'takeoverPhaseDialing',
  waking: 'takeoverPhaseWaking',
  freezing: 'boxFreezing',
  moving: 'boxMoving',
  restoring: 'boxRestoringArchived',
  phone: 'boxWakingPhoneIos',
  encoding: 'takeoverPhaseEncoding',
};

// TakeoverWaiting — the sentence in the middle of the screen before there is a frame. When taking over a frozen box or a phone,
// the first tens of seconds before the first frame are black, and a static "Waiting for the screen" looks just like a hang.
// So it says which step it is stuck on plus how many seconds that step has waited, ticking every second; movement shows it is still alive.
export function TakeoverWaiting({ phase, since, phone = '' }: { phase: ConnectPhase; since: number; phone?: string }) {
  const { t } = useTranslation();
  const [seconds, setSeconds] = useState(() => Math.max(0, Math.floor((Date.now() - since) / 1000)));
  useEffect(() => {
    setSeconds(Math.max(0, Math.floor((Date.now() - since) / 1000)));
    const timer = setInterval(() => setSeconds(Math.max(0, Math.floor((Date.now() - since) / 1000))), 1000);
    return () => clearInterval(timer);
  }, [since, phase]);
  return (
    <span data-testid="takeover-phase" data-phase={phase}>
      {t(phase === 'phone' && phone === 'android' ? 'boxWakingPhoneAndroid' : PHASE_LABEL_KEYS[phase])}
      <span className="ml-2 tabular-nums opacity-70" data-testid="takeover-phase-seconds">{t('elapsedSeconds', { count: seconds })}</span>
    </span>
  );
}

export const STATUS_LABEL_KEYS: Record<SessionStatus, string> = {
  connecting: 'takeoverStatusConnecting',
  live: 'takeoverStatusLive',
  reconnecting: 'takeoverStatusReconnecting',
  ended: 'takeoverStatusEnded',
  unauthorized: 'takeoverStatusUnauthorized',
  expired: 'takeoverStatusExpired',
  gone: 'takeoverStatusGone',
  frozen: 'takeoverStatusFrozen',
  returned: 'takeoverStatusReturned',
  no_credits: 'takeoverStatusNoCredits',
};

// TakeoverRequestText — "AI is waiting: …", "You are taking over", or the explanation when there is no request.
export function TakeoverRequestText({ c }: { c: TakeoverControls }) {
  const { t } = useTranslation();
  const { openTakeover, waitingNote, waitedFor, session } = c;
  if (!openTakeover) return <span className="text-muted-foreground">{session.status === 'live' ? t('takeoverNoRequest') : ''}</span>;
  return (
    <span>
      <span className="font-medium text-primary">
        {openTakeover.byHuman ? t('boxesStatusTakeover') : waitingNote ? t('takeoverAiWaiting', { note: waitingNote }) : t('takeoverAiWaitingNoNote')}
      </span>
      {waitedFor && <span className="ml-2 text-muted-foreground">{t('takeoverWaitedFor', { elapsed: waitedFor })}</span>}
    </span>
  );
}

// ScreenInputButtons — the two typing buttons for touch devices: bring up this device's keyboard, and paste this device's clipboard text into the box.
// Shared by the takeover button bar (TakeoverActionButtons) and the "use it" box screen (ActiveScreenReview in ReviewUsePage); disabled until connected.
// large: for the box page's title bar, with buttons at least 44pt on phones.
export function ScreenInputButtons({ c, large = false }: { c: TakeoverControls; large?: boolean }) {
  const { t } = useTranslation();
  const { interactive, softKeyboard, pasteHint, stageRef } = c;
  // Whether the keyboard was open at the moment of pressing: on iPhone tapping a button blurs the input first, so by click time it can no longer be told
  const keyboardWasOpen = useRef<boolean | null>(null);
  return (
    <>
      <Button
        variant={softKeyboard ? 'default' : 'outline'}
        size="icon-sm"
        className={large ? 'size-9 touch-input:size-11 max-md:size-11' : undefined}
        aria-label={t('takeoverKeyboard')}
        title={t('takeoverKeyboard')}
        aria-pressed={softKeyboard}
        disabled={!interactive}
        data-testid="keyboard-toggle"
        onPointerDown={(e) => {
          keyboardWasOpen.current = !!stageRef.current?.softKeyboardOpen;
          e.preventDefault();
        }}
        // A button taking focus would dismiss the keyboard first; prevent that here and let click decide whether it closes
        onMouseDown={(e) => e.preventDefault()}
        onClick={() => {
          const wasOpen = keyboardWasOpen.current ?? !!stageRef.current?.softKeyboardOpen;
          keyboardWasOpen.current = null;
          stageRef.current?.setSoftKeyboard(!wasOpen);
        }}
      ><KeyboardIcon /></Button>
      <Button
        variant={pasteHint ? 'default' : 'outline'}
        size="sm"
        className={large ? 'h-9 shrink-0 gap-1.5 touch-input:h-11 max-md:h-11' : 'shrink-0 gap-1.5'}
        title={t('takeoverPasteHint')}
        disabled={!interactive}
        data-testid="paste-button"
        // Like the keyboard button, don't take focus: pressing paste while the keyboard is open doesn't dismiss it first
        onPointerDown={(e) => e.preventDefault()}
        onMouseDown={(e) => e.preventDefault()}
        onClick={() => {
          void stageRef.current?.pasteFromDevice().then((pasted) => {
            // Can't read the clipboard (permission denied, clipboard empty): bring up this device's keyboard instead and use its paste
            if (!pasted) stageRef.current?.setSoftKeyboard(true);
          });
        }}
      ><PasteIcon />{t('takeoverPaste')}</Button>
    </>
  );
}

// TakeoverActionButtons — keyboard and paste for touch, Electron's capture-all-shortcuts, and hand back.
// large: for the box page's title bar, with buttons at least 44pt on phones.
export function TakeoverActionButtons({ c, large = false, before }: { c: TakeoverControls; large?: boolean; before?: ReactNode }) {
  const { t } = useTranslation();
  const { interactive, captureAll, setCaptureAll, stageRef, session, finished, handleReturn } = c;
  const iconClass = large ? 'size-9 touch-input:size-11 max-md:size-11' : undefined;
  return (
    <>
      {hasTouch && interactive && <ScreenInputButtons c={c} large={large} />}
      {isElectron && interactive && (
        <Button
          variant={captureAll ? 'default' : 'outline'}
          size="icon-sm"
          className={iconClass}
          aria-pressed={captureAll}
          aria-label={captureAll ? t('takeoverCaptureOn') : t('takeoverCaptureOff')}
          title={captureAll ? t('takeoverCaptureOn') : t('takeoverCaptureOff')}
          onClick={() => { setCaptureAll((v) => !v); stageRef.current?.focus(); }}
          data-testid="capture-toggle"
        ><LockIcon /></Button>
      )}
      {before}
      {session.takeover && !finished && (
        <Button
          size={large ? 'lg' : 'sm'}
          className={large ? 'h-11 min-h-11 shrink-0' : 'shrink-0'}
          disabled={session.returning}
          onClick={() => void handleReturn()}
          data-testid="return-button"
        >{t('takeoverReturn')}</Button>
      )}
    </>
  );
}

// TakeoverFullscreenBar — the bar pinned to the top in full-screen takeover:
// on the left what the AI is waiting for, on the right minimize, keyboard and hand back. Full screen covers the title bar, so all controls live in this bar.
// Placed at the top of the full-screen block (fixed inset-0), which must push its screen down by this bar's height itself (TAKEOVER_BAR_HEIGHT).
export const TAKEOVER_BAR_HEIGHT = 'calc(44px + var(--app-inset-top))';

export function TakeoverFullscreenBar({ c, onExitFullscreen }: { c: TakeoverControls; onExitFullscreen: () => void }) {
  const { t } = useTranslation();
  const compact = useIsCompactLayout();
  return (
    <div
      className="absolute inset-x-0 top-0 z-10 flex items-center gap-1.5 border-b pr-2"
      style={{
        paddingTop: 'var(--app-inset-top)',
        height: TAKEOVER_BAR_HEIGHT,
        background: 'color-mix(in srgb, var(--primary) 10%, var(--card))',
        borderColor: 'color-mix(in srgb, var(--primary) 30%, var(--border))',
      }}
      data-testid="takeover-fullscreen-bar"
    >
      <div className="min-w-0 flex-1 truncate pl-3 text-[12px]">
        <TakeoverRequestText c={c} />
      </div>
      {/* Keyboard goes left of minimize; both icon buttons use the same size, so neither is wider */}
      <TakeoverActionButtons c={c} large={compact} before={(
        <Button
          variant="outline"
          size="icon-sm"
          className={compact ? 'size-11 shrink-0' : 'shrink-0'}
          aria-label={t('takeoverExitFullscreen')}
          title={t('takeoverExitFullscreen')}
          onClick={onExitFullscreen}
          data-testid="fullscreen-exit"
        ><MinifyIcon /></Button>
      )} />
    </div>
  );
}

// TakeoverBody — the takeover screen itself: the operable screen, the hand-back failure notice, and the overlays after handing back (signed-out takeover page) and at the end.
// Signed-in people in the app go straight back to this box's screen after handing back (BoxTakeoverPage) and never stay on the handed-back overlay.
export function TakeoverBody({ c, embedded, onBackToList, onViewAspect, rotateToFit, zoomable, showReturned = true }: {
  c: TakeoverControls;
  embedded: boolean;
  onBackToList?: () => void;
  onViewAspect?: (ratio: number) => void;
  rotateToFit?: boolean;
  zoomable?: boolean;
  // Whether to say "Handed back" here after handing back. The box page in the app stays in place and turns read-only after handing back,
  // switching its own view, so another layer is neither needed nor wanted; even a single frame of it is too much.
  // Only the signed-out takeover link, which has nowhere else to go, needs it.
  showReturned?: boolean;
}) {
  const { t } = useTranslation();
  const { session, stageRef, interactive, finished, setSoftKeyboard, setStageFocused, hintPaste } = c;
  return (
    <div className="relative h-full min-h-0 w-full">
      <TakeoverStage
        ref={stageRef}
        frameUrl={finished && session.status !== 'returned' ? null : session.frameUrl}
        frameCanvas={finished && session.status !== 'returned' ? null : session.frameCanvas}
        frameCount={session.frameCount}
        deviceScreen={session.screenSource === 'device'}
        waitingLabel={finished || !session.phase
          ? t(STATUS_LABEL_KEYS[session.status])
          : <TakeoverWaiting phase={session.phase} since={session.phaseSince} phone={session.wakePhone} />}
        sendInput={session.sendInput}
        interactive={interactive}
        onSoftKeyboardChange={setSoftKeyboard}
        onFocusChange={setStageFocused}
        onViewAspect={onViewAspect}
        rotateToFit={rotateToFit}
        zoomable={zoomable}
        onStageSize={interactive ? session.reportViewSize : undefined}
        boxEditable={session.boxEditable}
        pressInput={session.pressInput}
        onHold={hintPaste}
      />
      {session.returnError && !finished && (
        <div className="absolute inset-x-0 top-3 flex justify-center px-3" data-testid="return-error">
          <div className="rounded-[8px] bg-destructive px-3 py-2 text-[13px] text-white shadow-[var(--shadow-l)]">{t('takeoverReturnFailed', { error: session.returnError })}</div>
        </div>
      )}
      {session.status === 'returned' && showReturned && (
        <div className="absolute inset-0 flex items-center justify-center bg-background/85 p-6" data-testid="returned-overlay">
          <div className="flex max-w-md flex-col gap-3 rounded-[10px] bg-card p-6 shadow-[var(--shadow-l)]">
            <div className="text-[15px] font-semibold">{t('takeoverReturned')}</div>
            {session.returnedNote && <div className="rounded-[6px] bg-muted px-3 py-2 text-[13px]" data-testid="returned-note">{session.returnedNote}</div>}
            <div className="text-[13px] text-muted-foreground">{t(session.returnedNote ? 'takeoverReturnedHint' : 'takeoverReturnedHintNoNote')}</div>
          </div>
        </div>
      )}
      {(session.status === 'unauthorized' || session.status === 'expired' || session.status === 'gone' || session.status === 'frozen' || session.status === 'ended' || session.status === 'no_credits') && (
        <div className="absolute inset-0 flex items-center justify-center bg-background/85 p-6" data-testid="ended-overlay">
          <div className="flex max-w-md flex-col gap-3 rounded-[10px] bg-card p-6 shadow-[var(--shadow-l)]">
            <div className="text-[15px] font-semibold">{t(STATUS_LABEL_KEYS[session.status])}</div>
            <div className="text-[13px] text-muted-foreground">{t(session.status === 'frozen' ? 'takeoverFrozenHint' : session.status === 'no_credits' ? 'reviewWakeNoCredits' : 'takeoverEndedHint')}</div>
            {/* Frozen while idle: "Wake" reconnects, and control wakes the box on that connection (the phone comes back too), with no need to reopen the link */}
            {(session.status === 'frozen' || (!embedded && onBackToList)) && (
              <div className="flex justify-end gap-2">
                {!embedded && onBackToList && <Button variant="outline" onClick={onBackToList}>{t('backToList')}</Button>}
                {session.status === 'frozen' && <Button onClick={session.reconnect} data-testid="takeover-wake">{t('boxWakeNow')}</Button>}
              </div>
            )}
          </div>
        </div>
      )}
    </div>
  );
}
