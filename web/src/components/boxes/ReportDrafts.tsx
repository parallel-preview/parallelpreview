import { saidToProduct } from '../../lib/reviewTalk';
import { SaidToProductTag } from './ReviewTalkSwitch';
import { useEffect, useState, type MutableRefObject, type ReactNode, type Ref, type RefObject, useLayoutEffect, useRef } from 'react';
import { useTranslation } from '../../i18n/react';
import { Button, Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle, Input, iconRegistry } from '../../shell';
import { grantVoiceConsent, hasVoiceConsent, voice as sharedVoice } from '../../shell';
import { LoadingSpinner } from '../common/LoadingSpinner';
import { VoiceConsentDialog } from './VoiceConsentDialog';
import { speechAvailable, useVoiceDictation } from '../../lib/voice/useVoiceDictation';
import type { PolishContext } from '../../lib/voice/polish';
import { MediaDownloadButton } from './MediaDownloadButton';
import { RecordingVideo } from './RecordingVideo';
import { ReportDelivery, reportContents } from './ReportDelivery';
import { TesterSent } from './TesterSent';
import { reviewTokenFor } from '../../lib/reviewAccess';
import { ImageLightbox } from './ImageLightbox';
import { recordingTime } from '../../shell';
import { closeLayer, pushLayer } from '../../lib/router';
import type { ReportDraft, ReviewRecording } from '../../shell';
import type { ReportReceipt } from '../../lib/reports';
import type { ReportTarget } from '../../lib/useReportReceipt';
import { isAttachment } from '../../host/review';
import { GUEST_NAME_MAX, guestName, setGuestName } from '../../lib/reportSender';

// Older app versions don't have these icon names: draw nothing
const PhotoIcon: (typeof iconRegistry)['photo'] = iconRegistry.photo ?? (() => null);
const MicIcon: (typeof iconRegistry)['audio-on'] = iconRegistry['audio-on'] ?? (() => null);

// ReportDrafts — the "Your report (N)" section and the result dialog after sending. Shared by the box page (sandbox section) and the draft section:
// circled images added to the report are listed below; tap a thumbnail to see it whole, tap the text to edit it, delete, add a sentence, attach images, and press "Hand to AI to fix" to send them all. State (typed text, sending, errors) is managed by the caller.

export type ReportSendState = 'idle' | 'sending' | 'sent' | 'failed';

function useBlobUrl(blob: Blob) {
  const [url, setUrl] = useState('');
  useEffect(() => { const value = URL.createObjectURL(blob); setUrl(value); return () => URL.revokeObjectURL(value); }, [blob]);
  return url;
}

// The thumbnail frame follows the image's aspect ratio (at most h-24): landscape images align to the top edge, all four corners rounded
export function BlobPreview({ blob }: { blob: Blob }) {
  const url = useBlobUrl(blob);
  if (!url) return null;
  return <img src={url} alt="" className="max-h-24 w-20 shrink-0 rounded-lg object-contain" />;
}

// Tap a thumbnail to see the whole circled image: pinch to zoom, double tap to enlarge (the same viewer as the draft section's large image).
function BlobLightbox({ blob, onClose }: { blob: Blob; onClose: () => void }) {
  const url = useBlobUrl(blob);
  if (!url) return null;
  return <ImageLightbox url={url} zoomable onClose={onClose} />;
}

// A circle's text: editable until sent. It looks like plain text, and only shows a background and caret when tapped; its height follows the text.
// With no text yet it looks like an input box, otherwise people can't tell they can tap and type (attached images often get sent without a description).
// When to save is up to ReportDraftSection (after a half-second pause, on blur, before sending).
function NoteText({ text, placeholder, disabled, onChange, onDone }: { text: string; placeholder: string; disabled: boolean; onChange: (text: string) => void; onDone: () => void }) {
  const [value, setValue] = useState(text);
  const editing = useRef(false);
  const field = useRef<HTMLTextAreaElement>(null);
  // When the saved text changes and the person isn't typing, take the saved text
  useEffect(() => { if (!editing.current) setValue(text); }, [text]);
  // Re-measure when the width changes too: the thumbnail is only drawn once the image arrives, so the text column narrows after the first measurement, and without re-measuring the second line onward gets clipped
  useLayoutEffect(() => {
    const el = field.current;
    if (!el) return;
    const fit = () => { el.style.height = 'auto'; el.style.height = `${el.scrollHeight}px`; };
    fit();
    let width = el.clientWidth;
    const observer = new ResizeObserver(() => { if (el.clientWidth !== width) { width = el.clientWidth; fit(); } });
    observer.observe(el);
    return () => observer.disconnect();
  }, [value]);
  return <textarea ref={field} rows={1} value={value} disabled={disabled} maxLength={2000} aria-label={placeholder} placeholder={placeholder}
    className={`-mx-2 -my-1 block w-[calc(100%+1rem)] resize-none overflow-hidden rounded-lg px-2 py-1 text-sm outline-none placeholder:text-muted-foreground focus:bg-background focus:ring-2 focus:ring-primary/50 ${value ? 'bg-transparent' : 'bg-foreground/5'}`}
    onFocus={() => { editing.current = true; }}
    onChange={(e) => { setValue(e.target.value); onChange(e.target.value); }}
    onBlur={() => { editing.current = false; onDone(); }}
    data-testid="report-note-text" />;
}

// Keep only images among picked, pasted or dropped files
const imageFiles = (list: FileList | null | undefined) => Array.from(list || []).filter((file) => file.type.startsWith('image/'));

export function RecordingDraft({ recording, onDelete, busy }: { recording: ReviewRecording; onDelete: () => void; busy: boolean }) {
  const { t } = useTranslation();
  const video = useRef<HTMLMediaElement | null>(null);
  return <div className="flex flex-col gap-2 rounded-xl bg-muted p-3" data-testid="recording-draft">
    <div className="flex flex-wrap items-center justify-between gap-2 text-sm"><span>{t(!recording.video && recording.audio ? 'reviewAudioRecording' : 'reviewRecording')} · {recordingTime(recording.durationMs)}</span><div className="flex items-center gap-2">
      {(recording.video || recording.audio) && <MediaDownloadButton source={(recording.video || recording.audio)!} name={`parallelpreview-recording-${recording.id}`} kind={recording.video ? 'video' : 'audio'} />}
      <Button variant="ghost" disabled={busy} onClick={onDelete}>{t('reportDelete')}</Button>
    </div></div>
    {recording.video && <RecordingVideo blob={recording.video} videoRef={video as RefObject<HTMLVideoElement | null>} />}
    {!recording.video && recording.audio && <AudioPreview blob={recording.audio} audioRef={video as RefObject<HTMLAudioElement | null>} />}
    {recording.transcript.length > 0 && recording.timingVersion !== 2 && <p className="text-xs text-amber-700 dark:text-amber-300" role="note">{t('reviewOldTranscriptTiming')}</p>}
    {recording.transcript.length > 0 && <div className="flex flex-col gap-1" data-testid="recording-transcript">
      {recording.transcript.filter((segment) => segment.text).map((segment, index) => <button key={index} type="button" className="flex w-full items-start gap-3 rounded-lg px-2 py-2 text-left text-sm hover:bg-background/60 focus-visible:outline-2 focus-visible:outline-primary" onClick={() => {
        if (!video.current) return;
        video.current.currentTime = segment.startMs / 1000;
        void video.current.play().catch(() => {});
      }} data-testid="recording-transcript-segment">
        <span className="w-12 shrink-0 font-mono tabular-nums text-muted-foreground">{recordingTime(segment.startMs)}</span>
        <span className="min-w-0 flex-1 whitespace-pre-wrap break-words">{saidToProduct(recording, segment) && <SaidToProductTag />}{segment.text}</span>
      </button>)}
    </div>}
  </div>;
}

// "Use it" in a browser records audio only: tapping the transcript still jumps to that second and plays.
export function AudioPreview({ blob, audioRef }: { blob: Blob; audioRef?: RefObject<HTMLAudioElement | null> }) {
  const [url, setUrl] = useState('');
  useEffect(() => { const value = URL.createObjectURL(blob); setUrl(value); return () => URL.revokeObjectURL(value); }, [blob]);
  return <audio ref={audioRef} controls src={url} className="mt-2 max-w-full" />;
}

interface SectionProps {
  draft?: ReportDraft;
  text: string;
  onTextChange: (text: string) => void;
  onTextBlur: () => void;
  // Save when typing pauses (the caller uses the same rules as saving on blur): no need to tap elsewhere first, and the text survives a reload or the app being closed
  onTextSave: (text: string) => void;
  busy: boolean;
  hasReports: boolean;
  sendState: ReportSendState;
  sendError: string;
  draftError: string;
  onDeleteNote: (id: string) => void;
  // Edit a circle's text (the caller uses lib/reportNoteEdit.ts to update the transcript too)
  onEditNote: (id: string, text: string) => void;
  onDeleteRecording: (id: string) => void;
  onDiscard: () => void;
  // The textarea blurs and saves the moment send is pressed; this ref skips that blur save (the send itself carries the typed text)
  skipDraftSave: MutableRefObject<boolean>;
  onSend: () => void;
  // Button to the left of the send button (on the box page with a handover, "Done reviewing")
  secondaryAction?: ReactNode;
  // The line under the send row: which AI conversation the feedback goes back to, and whether the person needs to go back there (only for handovers from a remote AI)
  sendHint?: string;
  // The send row: on the box page, scrolled into view when a report item is added
  actionsRef?: Ref<HTMLDivElement>;
  // Attached images: the caller adds each as one item in the draft (lib/reportImages.ts)
  onAttachImages?: (files: File[]) => void;
  // Voice input (the same JarvisVoice dictation as the box chat box): token exchanges for a transcription voice token,
  // context is the context for the AI polish (box name, goal). Without it there is no microphone
  dictation?: { token: string; context?: () => PolishContext | Promise<PolishContext> };
  // Signed-out people can leave a name before sending (GuestNameField)
  askName?: boolean;
  // Send button label: "Hand to AI to fix" on the box page; "Send" for testers who came in through a link sent out for testing (it goes to the person who sent the test)
  sendLabel?: string;
  // The line under the title: while the review twin is still using this version, says what it picks will be added here
  status?: ReactNode;
}

// GuestNameField — signed-out people can leave a name before sending (optional): so whoever drew it, opened the box, and the AI know who said it; otherwise it's "Guest" plus a number.
// It sits above the comment box and is empty every time it opens; the browser does not fill it in either (autoComplete).
export function GuestNameField({ disabled }: { disabled: boolean }) {
  const { t } = useTranslation();
  const [name, setName] = useState(guestName);
  return <label className="flex flex-col gap-1.5" data-testid="report-guest-name">
    <span className="text-sm font-medium">{t('reportGuestName')}</span>
    <Input className="h-11 rounded-xl border-transparent bg-muted" value={name} maxLength={GUEST_NAME_MAX} placeholder={t('reportGuestNamePlaceholder')} autoComplete="off" disabled={disabled}
      onChange={(e) => { setName(e.target.value); setGuestName(e.target.value); }} />
  </label>;
}

export function ReportDraftSection({ draft, text, onTextChange, onTextBlur, onTextSave, busy, hasReports, sendState, sendError, draftError, onDeleteNote, onEditNote, onDeleteRecording, onDiscard, skipDraftSave, onSend, secondaryAction, sendHint, actionsRef, onAttachImages, dictation, askName = false, sendLabel, status }: SectionProps) {
  const { t } = useTranslation();
  const imageInput = useRef<HTMLInputElement>(null);
  const field = useRef<HTMLTextAreaElement>(null);
  const [dragging, setDragging] = useState(false);
  // The circled image currently viewed whole: push one more history entry so back / previous page closes the large image first
  const [viewing, setViewing] = useState<Blob | null>(null);
  // Unsaved edits to a circle's text: saved after a half-second pause; saved immediately when leaving that text, pressing send or discard, or leaving this page.
  // On iOS tapping a button doesn't always blur the input, so save before sending ourselves so the send carries the edited text.
  const pendingNotes = useRef(new Map<string, { text: string; timer: ReturnType<typeof setTimeout> }>());
  const editNote = useRef(onEditNote); editNote.current = onEditNote;
  const saveNote = (id: string) => {
    const pending = pendingNotes.current.get(id);
    if (!pending) return;
    clearTimeout(pending.timer); pendingNotes.current.delete(id);
    editNote.current(id, pending.text);
  };
  const changeNote = (id: string, value: string) => {
    clearTimeout(pendingNotes.current.get(id)?.timer);
    pendingNotes.current.set(id, { text: value, timer: setTimeout(() => saveNote(id), 500) });
  };
  const saveNotes = () => [...pendingNotes.current.keys()].forEach(saveNote);
  useEffect(() => () => saveNotes(), []); // eslint-disable-line react-hooks/exhaustive-deps
  useEffect(() => {
    if (!viewing) return;
    const onPop = () => setViewing(null);
    window.addEventListener('popstate', onPop);
    return () => window.removeEventListener('popstate', onPop);
  }, [viewing]);
  // Save only after a half-second pause, not the whole draft (which may include recordings) on every keystroke; finishes saving even if this section is collapsed.
  // Cancel before sending or discarding: otherwise this save runs after a successful send and writes the sent text back into a new draft, which reappears on reload
  const saveTimer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  // Voice arrives segment by segment, and each must follow the text written by the previous one, without waiting for the caller to re-render
  const textRef = useRef(text); textRef.current = text;
  const changeText = (value: string) => {
    textRef.current = value;
    onTextChange(value);
    clearTimeout(saveTimer.current);
    saveTimer.current = setTimeout(() => onTextSave(value), 500);
  };
  const send = () => { clearTimeout(saveTimer.current); skipDraftSave.current = false; saveNotes(); onSend(); };
  // "Send" in the dictation bar: it only counts once the text is written back. The caller sends the text from its render, so wait until this section receives the new text (the next render) before sending
  const [sendAfterVoice, setSendAfterVoice] = useState(false);
  const voice = useVoiceDictation({
    sessionToken: dictation?.token || '',
    getInput: () => textRef.current,
    setInput: changeText,
    onSend: () => setSendAfterVoice(true),
    polish: { context: () => dictation?.context?.() ?? {} },
    onDeferToJarvisVoice: () => field.current?.focus(),
  });
  useEffect(() => {
    if (!sendAfterVoice) return;
    setSendAfterVoice(false);
    if (!busy && hasReports && draft) send();
  }, [sendAfterVoice]); // eslint-disable-line react-hooks/exhaustive-deps
  // Offer "Revert to original" only while the polished text can still be found (hidden once the person has changed it)
  const polishedShown = !!voice.polished && !voice.isVoiceMode && sharedVoice.revertPolish(text, voice.polished) !== null;
  const [voiceConsentOpen, setVoiceConsentOpen] = useState(false);
  const startVoice = () => {
    if (hasVoiceConsent()) void voice.startRecording();
    else setVoiceConsentOpen(true);
  };
  // Show nothing (not 0) before any item is added: sent reports often sit right below, and a 0 looks as if they weren't counted
  const draftCount = (draft?.notes.length || 0) + (draft?.recordings.length || 0);
  return <section className="flex flex-col gap-3" data-testid="review-drafts"><h2 className="font-semibold">{draftCount ? t('reviewYourReports', { count: draftCount }) : t('reviewYourReportsEmpty')}</h2>
    {status}
    {draft?.notes.map((note) => <div key={note.id} className="flex flex-col gap-3 rounded-xl bg-muted p-3">
      <div className="flex items-start gap-3">{note.image && <button type="button" className="shrink-0 rounded-lg focus-visible:outline-2 focus-visible:outline-primary" aria-label={t('composerViewImage')} onClick={() => { pushLayer(); setViewing(note.image!); }} data-testid="report-note-image"><BlobPreview blob={note.image} /></button>}<div className="min-w-0 flex-1"><NoteText text={note.text} placeholder={t(isAttachment(note.source) ? 'reportExplainAttachment' : 'reportExplain')} disabled={busy} onChange={(value) => changeNote(note.id, value)} onDone={() => saveNote(note.id)} /><p className="mt-2 text-xs text-muted-foreground">{note.source.label}{note.source.seconds != null && ` · ${note.source.seconds.toFixed(1)}s`}</p>{note.audio && <AudioPreview blob={note.audio} />}</div></div>
      <div className="flex flex-wrap items-center justify-end gap-2">
        {note.image && <MediaDownloadButton source={note.image} name={`parallelpreview-screenshot-${note.id}`} kind="image" />}
        {note.audio && <MediaDownloadButton source={note.audio} name={`parallelpreview-audio-${note.id}`} kind="audio" />}
        <Button variant="ghost" disabled={busy} aria-label={t('reportDelete')} onClick={() => onDeleteNote(note.id)}>{t('reportDelete')}</Button>
      </div>
    </div>)}
    {draft?.recordings.map((recording) => <RecordingDraft key={recording.id} recording={recording} busy={busy} onDelete={() => onDeleteRecording(recording.id)} />)}
    {askName && <GuestNameField disabled={busy} />}
    {polishedShown && <div className="-mb-2 flex items-center gap-2 text-[12px] text-muted-foreground" data-testid="report-polished">
      <span className="min-w-0 truncate">{t(voice.polished?.text ? 'voicePolished' : 'voicePolishedEmpty')}</span>
      <button type="button" className="shrink-0 rounded px-1 font-medium text-primary [@media(hover:hover)]:hover:underline" onClick={voice.revertPolish} data-testid="report-polish-revert">{t('voiceRevertToRaw')}</button>
    </div>}
    {/* The overall note and attached images share one box: pick from photos or files, or paste or drag in on desktop; each image becomes an item above. The box grows with the text and has no resize handle (it would float over the attachment row).
        While recording, the whole box becomes the dictation bar (the same one as the box chat box): Cancel = stop and keep the text in the box; Send = stop and hand to the AI once written.
        Keep spaces on both sides of the box's color classes: Tailwind can't scan a class glued to ${…}, so it isn't generated and the ring takes the text color */}
    {voice.isVoiceMode ? <sharedVoice.DictationBar isPreparing={voice.isPreparing} isTranscribing={voice.isTranscribing} isPolishing={voice.isPolishing}
      isRecognizing={voice.activity === 'recognizing'} audioLevels={voice.audioLevels} transcript={voice.transcript}
      onCancel={voice.stopForInsert} onSend={voice.stopForSend} surface="field" />
    : <div className={`flex flex-col rounded-xl bg-muted ${dragging ? 'ring-2 ring-primary' : 'focus-within:ring-2 focus-within:ring-primary/70'}`}
      onDragOver={(e) => { if (!onAttachImages || busy || !Array.from(e.dataTransfer.types).includes('Files')) return; e.preventDefault(); setDragging(true); }}
      onDragLeave={(e) => { if (!e.currentTarget.contains(e.relatedTarget as Node | null)) setDragging(false); }}
      onDrop={(e) => { setDragging(false); const files = imageFiles(e.dataTransfer.files); if (!onAttachImages || busy || !files.length) return; e.preventDefault(); onAttachImages(files); }}>
      <textarea ref={field} aria-label={t('reviewOverall')} placeholder={t('reviewOverall')} maxLength={2000} className="field-sizing-content min-h-24 resize-none bg-transparent p-3 text-sm outline-none" value={text} disabled={busy} onChange={(e) => changeText(e.target.value)} onBlur={() => { clearTimeout(saveTimer.current); onTextBlur(); }}
        onPaste={(e) => { const files = imageFiles(e.clipboardData.files); if (!onAttachImages || !files.length) return; e.preventDefault(); onAttachImages(files); }} />
      {(onAttachImages || (dictation && speechAvailable())) && <div className="flex items-center gap-3 px-3 pb-3">
        {onAttachImages && <>
          <button type="button" data-slot="button" disabled={busy} className="relative flex h-9 shrink-0 items-center gap-1.5 rounded-full bg-foreground/5 px-3 text-[13px] text-foreground/80 hover:bg-foreground/10 hover:text-foreground focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-primary disabled:opacity-50" onClick={() => imageInput.current?.click()} data-testid="report-attach-image"><PhotoIcon className="size-4" aria-hidden="true" />{t('reportAttachImage')}</button>
          <span className="min-w-0 text-xs text-muted-foreground touch-input:hidden">{t('reportAttachDropHint')}</span>
          <input ref={imageInput} type="file" accept="image/*" multiple hidden onChange={(e) => { const files = imageFiles(e.target.files); e.target.value = ''; if (files.length) onAttachImages(files); }} data-testid="report-attach-input" />
        </>}
        {/* On touch devices the host extends the hit area of data-slot="button" buttons to 44px with ::after, so the button itself must be relative:
            without it that hit area fills the whole positioned block outside, and any swipe or tap in the report area starts recording */}
        {dictation && speechAvailable() && <button type="button" data-slot="button" disabled={busy} className="relative ml-auto flex size-9 shrink-0 items-center justify-center rounded-full bg-foreground/5 text-foreground/80 hover:bg-foreground/10 hover:text-foreground focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-primary disabled:opacity-50"
          aria-label={t('composerVoice')} title={t('composerVoice')} onClick={startVoice} data-testid="report-voice"><MicIcon className="size-5" aria-hidden="true" /></button>}
      </div>}
    </div>}
    {voice.notice && <p className="text-sm text-amber-700 dark:text-amber-300" role="status" data-testid="report-voice-notice">{t(voice.notice)}</p>}
    {draftError && <p className="text-sm text-amber-700 dark:text-amber-300" role="status">{draftError}</p>}
    {sendError && <p className="rounded-lg bg-destructive/10 p-3 text-sm text-destructive-text" data-testid="report-send-inline-error">{sendError}</p>}
    {hasReports && <Button variant="outline" disabled={busy} onClick={() => { clearTimeout(saveTimer.current); saveNotes(); onDiscard(); }} data-testid="review-discard">{t('reviewDiscardDraft')}</Button>}
    {/* Space below for content plus the phone's bottom safe area when scrolled into view, so it doesn't touch the screen bottom or sit under the Home bar */}
    <div ref={actionsRef} className="flex gap-3" style={{ scrollMarginBottom: 'calc(1rem + var(--app-inset-bottom))' }}>
      {secondaryAction}
      <Button className="h-11 flex-1" disabled={busy || !hasReports || !draft} onPointerDown={() => { skipDraftSave.current = true; }} onPointerCancel={() => { skipDraftSave.current = false; }} onClick={send} data-testid="review-send" aria-busy={sendState === 'sending'}>{sendState === 'sending' && <LoadingSpinner />}{sendState === 'sending' ? t('reportSending') : sendError ? t('reportRetry') : sendLabel || t('reviewSend')}</Button>
    </div>
    {sendHint && <p className="text-sm leading-6 text-muted-foreground" data-testid="review-send-where">{sendHint}</p>}
    {viewing && <BlobLightbox blob={viewing} onClose={() => { if (!closeLayer()) setViewing(null); }} />}
    {voiceConsentOpen && <VoiceConsentDialog onClose={() => setVoiceConsentOpen(false)} onAllow={() => { grantVoiceConsent(); setVoiceConsentOpen(false); void voice.startRecording(); }} />}
  </section>;
}

// ReportSendDialog — the result dialog after pressing send: sending, failed (the draft is kept, can retry), delivered (whether the AI received it).
export function ReportSendDialog({ open, sendState, sendError, draft, receipt, target, byOther = false, onClose, onRetry }: {
  open: boolean; sendState: ReportSendState; sendError: string; draft?: ReportDraft; receipt: ReportReceipt | null; target: ReportTarget; byOther?: boolean; onClose: () => void; onRetry: () => void;
}) {
  const { t } = useTranslation();
  return <Dialog open={open} onOpenChange={(next) => { if (sendState !== 'sending' && !next) onClose(); }}>
    {/* Tap outside the panel to close (blocked by onOpenChange while sending); no description under the title once delivered */}
    <DialogContent showCloseButton={sendState !== 'sending'} {...(sendState === 'sent' ? { 'aria-describedby': undefined } : {})} data-testid="report-send-result">
      <DialogHeader><DialogTitle>{t(sendState === 'sending' ? 'reportSending' : sendState === 'failed' ? 'reportSendFailedTitle' : receipt?.tester ? 'testerSentTitle' : 'reportSentTitle')}</DialogTitle>
        {sendState !== 'sent' && <DialogDescription>{t(sendState === 'sending' ? 'reportSendingHint' : 'reportDraftRetained')}</DialogDescription>}
      </DialogHeader>
      {sendState === 'sending' && <div role="status" aria-busy="true" className="flex flex-col items-center gap-3 py-6 text-sm" data-testid="report-upload-loader"><LoadingSpinner className="size-6" /><span>{reportContents(t, draft?.notes.length || 0, draft?.recordings.length || 0)}</span></div>}
      {sendState === 'failed' && <p role="alert" className="rounded-lg bg-destructive/10 p-3 text-sm text-destructive-text">{sendError}</p>}
      {sendState === 'sent' && receipt && (receipt.tester
        ? <TesterSent key={receipt.id} boxId={target.id} token={reviewTokenFor(target.id)} tester={receipt.tester} />
        : <ReportDelivery key={receipt.id} receipt={receipt} target={target} byOther={byOther} />)}
      {sendState !== 'sending' && <DialogFooter>
        <Button variant="outline" className="h-11" onClick={onClose}>{t(sendState === 'failed' ? 'reportBackToDraft' : target.kind === 'design' ? 'reportBackToDesign' : 'reportBackToBox')}</Button>
        {sendState === 'failed' && <Button className="h-11" onClick={onRetry}>{t('reportRetry')}</Button>}
      </DialogFooter>}
    </DialogContent>
  </Dialog>;
}
