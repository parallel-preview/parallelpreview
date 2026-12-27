import type { ChangeEvent, KeyboardEvent, Ref } from 'react';
import { Button, Input, cn } from './host/ui';
import { recordingTime, type ReviewRecorder, type ReviewRecordingStatus } from './reviewRecording';
import { VoiceActivityHint } from './VoiceActivityHint';
import { useReviewTranslation } from './reviewI18n';
import { laserScrolls } from './laser';

// The bar at the bottom while recording: one transcript line, then Discard / Laser pointer / Screenshot / Finish.
// Shared by ParallelPreview's "use it" view and the host app's change-request flow.
// laser: only passed when this screen supports the laser pointer (web products opened in older native app shells do not);
//   without it there are three buttons.
// idleHint: shown on the line before anything is said (e.g. "say what to change as you use it"). beforeMs: length already
//   recorded before the app went to the background, so the timer continues from there.
// waiting: what the line says while recording has not started and something else is pending (e.g. the box is waking up).
//   When given, the left button reads "Leave": nothing was recorded yet, so there is nothing to discard.
// typed: adds a text field above the buttons, so the change can be typed when speaking is not possible or the mic is off.
//   ask: what the line asks the person to do first (e.g. type a sentence).
// busy: 'shot' means a screenshot is in progress (redrawing the whole page takes seconds, longer on phones): the screenshot
//   button reads "Taking screenshot…" and the others wait for it.
export function ReviewControls({ recorder, stop, discard, report, status, error, busy = null, beforeMs = 0, laser, idleHint, waiting, typed, ask = '', className }: {
  recorder: ReviewRecorder | null; stop: () => void; discard: () => void; report: () => void; status: ReviewRecordingStatus; error: string;
  busy?: 'save' | 'discard' | 'shot' | null; beforeMs?: number; laser?: { on: boolean; toggle: () => void }; idleHint?: string; waiting?: string;
  typed?: { value: string; onChange: (value: string) => void; placeholder: string; inputRef?: Ref<HTMLInputElement> }; ask?: string; className?: string;
}) {
  const { t } = useReviewTranslation();
  // Errors in red; the no-microphone notice and the "do this first" prompt in amber.
  const notice = recorder && !recorder.audioAvailable ? t(typed ? 'reviewMicUnavailableType' : recorder.audioOnly ? 'reviewMicUnavailableAudio' : 'reviewMicUnavailable') : '';
  const warning = error || ask || notice;
  const quiet = !status.transcript;
  const cell = 'h-auto min-h-11 min-w-0 py-1 whitespace-normal px-1 text-xs leading-4 sm:text-sm';
  return <div data-testid="review-use-controls" className={cn('flex shrink-0 flex-col gap-1 border-t border-border bg-card px-3 pt-1', className)} style={{ paddingBottom: 'max(8px,var(--review-safe-bottom,var(--app-inset-bottom)))' }}>
    {/* One fixed line even between utterances. Resizing this footer resizes the remote screen and its input coordinates. */}
    <div className="flex w-full shrink-0 items-center gap-2">
      <div className="flex h-4 min-w-0 flex-1 items-center justify-center gap-2 overflow-hidden whitespace-nowrap text-xs leading-4" data-testid="review-live-transcript">
        {/* rtl + ltr isolate: a long utterance keeps its latest words visible and truncates the start. */}
        {warning ? <p role="alert" className={`min-w-0 truncate ${error ? 'text-destructive' : 'text-amber-700 dark:text-amber-300'}`}>{warning}</p>
          : !recorder && !busy ? <p role="status" className="min-w-0 truncate text-muted-foreground">{waiting || t('reviewPreparing')}</p>
          // One thing at a time: text is queued and shown in turn; the hint only shows when there is no text (liveLine.ts)
          : !busy && status.hint !== 'idle' ? <VoiceActivityHint activity={status.hint} />
          : quiet && laser?.on ? <p role="status" className="min-w-0 truncate text-muted-foreground" data-testid="review-laser-hint">{t(laserScrolls() ? 'reviewLaserHint' : 'reviewLaserHintStream')}</p>
          : quiet && idleHint ? <p role="status" className="min-w-0 truncate text-muted-foreground">{idleHint}</p>
          // Heard text only grows; no extra spinner while polishing, so text does not flicker in and out
          : <p className="min-w-0 truncate" dir="rtl"><bdi dir="ltr">{status.transcript}</bdi></p>}
      </div>
    </div>
    {/* Enter only dismisses the keyboard (Input ignores Enter during IME composition); sending is still the Finish button. */}
    {typed && <Input ref={typed.inputRef} enterKeyHint="done" value={typed.value} placeholder={typed.placeholder} disabled={!!busy}
      onChange={(event: ChangeEvent<HTMLInputElement>) => typed.onChange(event.target.value)} onKeyDown={(event: KeyboardEvent<HTMLInputElement>) => { if (event.key === 'Enter') event.currentTarget.blur(); }} data-testid="review-typed" />}
    <div className={`grid w-full gap-2 ${laser ? 'grid-cols-4' : 'grid-cols-3'}`}>
      {/* Discard does not wait for recording to start: while the box is waking, the product page is loading or fails to open,
          this is the only way out (iOS has no hardware back button). discard must work while recorder is still null. */}
      <Button className={`${cell} border-destructive text-destructive hover:border-destructive hover:bg-destructive/10 focus-visible:ring-destructive/35`} variant="outline" disabled={!!busy} onClick={discard} data-testid="review-discard">{t(busy === 'discard' ? 'reviewDiscardingRecording' : !recorder && waiting ? 'reviewLeave' : 'reviewDiscardRecording')}</Button>
      {/* On: outline with a light fill, not solid like Finish, so it does not look like a second primary button. */}
      {laser && <Button className={cn(cell, laser.on && 'border-primary bg-primary/10 text-primary hover:bg-primary/15')} variant="outline" aria-pressed={laser.on} disabled={!!busy} onClick={laser.toggle} data-testid="review-laser">{t('reviewLaser')}</Button>}
      <Button className={cell} variant="outline" disabled={!recorder || !!busy} onClick={report} data-testid="review-screenshot">{t(busy === 'shot' ? 'reviewTakingScreenshot' : 'reviewScreenshot')}</Button>
      {/* The elapsed time lives on the finish button, so the recorded screen stays uncovered. */}
      <Button data-testid="review-finish-recording" className={`${cell} flex-col gap-0`} disabled={!recorder || !!busy} onClick={stop}>
        {busy === 'save' ? t('reviewSavingRecording') : <><span className="flex items-center gap-1 text-sm font-semibold leading-4 tabular-nums">{recorder && <span aria-hidden="true" className="size-2 shrink-0 animate-pulse rounded-full bg-red-400" data-testid="review-recording-dot" />}<span data-testid="review-recording-time">{recordingTime(beforeMs + status.seconds * 1000)}</span></span><span>{t('reviewFinishRecording')}</span></>}
      </Button>
    </div>
  </div>;
}
