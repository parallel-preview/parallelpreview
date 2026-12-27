import { useEffect, useMemo, useRef, useState, type ReactNode } from 'react';
import { useTranslation } from '../../i18n/react';
import { Tabs, TabsContent, iconRegistry } from '../../shell';
import { ReviewRoundTabs } from './ReviewRoundTabs';
import { ReportDelivery } from './ReportDelivery';
import { SentReportContent } from './SentReportContent';
import { ReportDraftSection, ReportSendDialog } from './ReportDrafts';
import { isTwinNote } from '../../lib/reviewTwin';
import type { ReviewRound } from '../../lib/reviewRounds';
import type { ReportComposer } from '../../lib/useReportComposer';
import type { ReportTarget } from '../../lib/useReportReceipt';
import type { PolishContext } from '../../lib/voice/polish';
import { guestNumbers, senderLabel } from '../../lib/reportSender';
import type { BoxMessage } from '../../api/types';

// ReviewThread — the sandbox section of the box page: the row of "AI round / human round" tabs and each round's content.
//   AI rounds      content drawn by the caller (renderAiRound): each step the AI took.
//   Human rounds   each report sent and its delivery status (ReportDelivery: queued, received by the AI…), with the sent content below (SentReportContent);
//                  the writable round (turn write) starts with "Your report": typing, speaking or attaching images is enough to send, no circling needed first. State and actions live in useReportComposer.
//                  A round where the person pressed "Reviewed, passed" (turn passed) takes no report and only says this version passed.
//   Switching      when a report item is added (after circling, or returning from a recording) switch to the writable round and scroll "Hand to AI to fix" into view; after sending, switch to that report's round;
//                  while on the newest round, follow newer rounds; people looking at an older round aren't pulled away.

const PassedIcon = iconRegistry['check-circle'];

// Find the nearest scrolling ancestor
function scrollParent(element: HTMLElement): HTMLElement | null {
  for (let node = element.parentElement; node; node = node.parentElement) {
    const { overflowY } = getComputedStyle(node);
    if (overflowY === 'auto' || overflowY === 'scroll') return node;
  }
  return null;
}

// Scroll the "Hand to AI to fix" row to the bottom of the view. Screenshots, design images and fresh recordings above it grow taller later (iOS takes seconds to read a recording), so re-align whenever they do;
// stop moving once the person touches the screen. WebKit doesn't always notify ResizeObserver of image loads while idle, so also re-align when images and videos finish loading.
function keepInView(target: HTMLElement): () => void {
  const scroller = scrollParent(target);
  const content = (scroller?.firstElementChild as HTMLElement | null) || target;
  const align = () => target.scrollIntoView({ block: 'end' });
  const touches = ['touchstart', 'wheel', 'pointerdown', 'keydown'] as const, loads = ['load', 'loadedmetadata'] as const;
  const observer = new ResizeObserver(align);
  const stop = () => {
    observer.disconnect(); clearTimeout(timer);
    touches.forEach((name) => scroller?.removeEventListener(name, stop));
    loads.forEach((name) => content.removeEventListener(name, align, true));
  };
  const timer = setTimeout(stop, 20_000);
  touches.forEach((name) => scroller?.addEventListener(name, stop, { passive: true }));
  // load doesn't bubble, so listen in the capture phase
  loads.forEach((name) => content.addEventListener(name, align, true));
  observer.observe(content);
  return stop;
}

interface Props {
  target: ReportTarget;
  composer: ReportComposer;
  // Newest first (reviewRounds in lib/reviewRounds.ts)
  rounds: ReviewRound[];
  // Messages read back: human rounds look up the sent content by the receipt id
  messages: BoxMessage[];
  renderAiRound: (round: ReviewRound) => ReactNode;
  // Before any report exists, tabs read "What it did / Human review" rather than AI1 / Human1
  simpleLabels?: boolean;
  // Which round to open on; defaults to the newest round
  initialRoundId?: string;
  discardConfirm: string;
  // Button to the left of the send button (on the box page with a handover waiting, "Reviewed, passed")
  secondaryAction?: ReactNode;
  // The line under a passed round (the handover link moves on to the next version)
  passedHint?: string;
  // The line under the send row (ReportDraftSection's sendHint)
  sendHint?: string;
  dictation?: { token: string; context?: () => PolishContext | Promise<PolishContext> };
  // The account that opened the box is viewing: each report is labeled with who sent it (another account, a guest); reports from this account aren't labeled.
  // Absent means someone else is viewing (a guest, another account): while the AI hasn't received it, the receipt adds a line asking them to tell the person who owns the conversation
  senders?: string;
  // Signed-out people can leave a name before sending
  askName?: boolean;
  // Send button label (ReportDraftSection's sendLabel)
  sendLabel?: string;
  // The line under the report title (ReportDraftSection's status): the review twin is still using this version
  draftStatus?: ReactNode;
}

export function ReviewThread({ target, composer, rounds, messages, renderAiRound, simpleLabels = false, initialRoundId = '', discardConfirm, secondaryAction, passedHint, sendHint, dictation, senders, askName = false, sendLabel, draftStatus }: Props) {
  const { t } = useTranslation();
  const { draft, text, busy, hasReports, sendState, sendError, draftError } = composer;
  // Guests without a name are numbered by the order of their first report: the same person keeps the same number in every round
  const numbers = useMemo(() => guestNumbers(messages.map((message) => message.report)), [messages]);
  const latestId = rounds[0]?.id || '';
  const [panel, setPanel] = useState(initialRoundId);
  const active = rounds.find((round) => round.id === panel) || rounds.find((round) => round.id === latestId) || rounds[0];
  const sendRow = useRef<HTMLDivElement>(null);
  const draftCount = useRef(0), previousLatest = useRef(''), historyOpened = useRef(false);
  const editRoundId = rounds.find((round) => round.turn === 'write')?.id;
  // A report item was added (back on this page after recording, or after circling): switch to the writable round and stop right at the "Hand to AI to fix" row, so the person needn't scroll and look for it.
  // Items added by the review twin don't count: they are added in the background while the person looks at something else, so the view isn't pulled away.
  const [revealSend, setRevealSend] = useState(0);
  const ownNotes = draft?.notes.filter((note) => !isTwinNote(note.id)).length || 0;
  useEffect(() => {
    const count = ownNotes + (draft?.recordings.length || 0);
    if (count > draftCount.current && editRoundId) {
      setPanel(editRoundId);
      setRevealSend((value) => value + 1);
    }
    draftCount.current = count;
  }, [ownNotes, draft?.recordings.length, editRoundId]);
  useEffect(() => {
    if (!revealSend || !sendRow.current) return;
    return keepInView(sendRow.current);
  }, [revealSend]);
  const receiptCount = rounds.reduce((count, round) => count + round.receipts.length, 0);
  useEffect(() => {
    if (!receiptCount || historyOpened.current) return;
    historyOpened.current = true;
    if (!hasReports) setPanel(latestId);
  }, [receiptCount, hasReports, latestId]);
  useEffect(() => {
    // Follow the latest round only while the reader is already viewing the latest one.
    // Someone inspecting an older turn keeps their selection and horizontal position.
    if (previousLatest.current && panel === previousLatest.current && latestId !== previousLatest.current) setPanel(latestId);
    previousLatest.current = latestId;
  }, [latestId, panel]);
  // After sending, stay on that report's round
  const sentId = composer.receipt?.id;
  useEffect(() => {
    const round = sentId && rounds.find((item) => item.receipts.some((receipt) => receipt.id === sentId));
    if (round) setPanel(round.id);
  }, [sentId]); // eslint-disable-line react-hooks/exhaustive-deps
  // The result dialog prefers the copy read back (with the time the AI received it), falling back to the one just sent
  const shownReceipt = rounds.flatMap((round) => round.receipts).find((receipt) => receipt.id === sentId) || composer.receipt;
  // After "Reviewed, passed" the report box is replaced by the passed block: scroll it into view, not hidden under the sticky round tabs
  const passedCard = useRef<HTMLDivElement>(null);
  const passedShown = active?.turn === 'passed';
  useEffect(() => { if (passedShown) passedCard.current?.scrollIntoView({ block: 'nearest' }); }, [passedShown]);
  if (!active) return null;
  return <>
    <Tabs value={active.id} onValueChange={setPanel} className="gap-5">
      <ReviewRoundTabs rounds={rounds} activeId={active.id} simpleLabels={simpleLabels} />
      <TabsContent value={active.id} className="min-h-[calc(100dvh-100px-var(--app-inset-top)-var(--app-inset-bottom))]">
        {active.kind === 'ai' ? renderAiRound(active) : <div className="flex flex-col gap-5">
          {active.turn === 'passed' && <div ref={passedCard} role="status" className="flex scroll-mt-16 items-start gap-3 rounded-xl bg-muted p-4" data-testid="review-passed">
            <PassedIcon className="mt-0.5 size-5 shrink-0" aria-hidden="true" />
            <div className="flex min-w-0 flex-col gap-1">
              <p className="text-sm font-semibold">{t('reviewPassed')}</p>
              {passedHint && <p className="text-[13px] text-muted-foreground">{passedHint}</p>}
            </div>
          </div>}
          {active.turn === 'write' && <ReportDraftSection draft={draft} text={text} onTextChange={composer.setText} busy={busy} hasReports={hasReports} sendState={sendState} sendError={sendError} draftError={draftError}
            onTextBlur={() => { if (!composer.skipDraftSave.current && !composer.sending.current) void composer.saveText(text); composer.skipDraftSave.current = false; }}
            onTextSave={(value) => { if (!composer.sending.current) void composer.saveText(value); }}
            onDeleteNote={composer.deleteNote} onEditNote={composer.editNote} onDeleteRecording={composer.deleteRecording}
            onDiscard={() => composer.discard(discardConfirm)}
            skipDraftSave={composer.skipDraftSave} onSend={() => void composer.send()} actionsRef={sendRow} onAttachImages={composer.attachImages}
            dictation={dictation} secondaryAction={secondaryAction} sendHint={sendHint} askName={askName} sendLabel={sendLabel} status={draftStatus} />}
          {active.receipts.length > 0 && <section className="flex flex-col gap-5" data-testid="report-history">
            {active.receipts.map((receipt) => {
              const report = messages.find((message) => message.report?.id === receipt.id)?.report;
              const sender = senders !== undefined ? senderLabel(report?.from, numbers, senders, t) : '';
              return <div key={receipt.id} className="flex flex-col gap-3 rounded-xl border border-border bg-card p-4">
                {sender && <p className="break-words text-[13px] text-muted-foreground" data-testid="report-sender" data-sender={sender}>{t('reportSentBy', { who: sender })}</p>}
                <ReportDelivery receipt={receipt} target={target} byOther={senders === undefined} />
                {report && <SentReportContent report={report} />}
              </div>;
            })}
          </section>}
        </div>}
      </TabsContent>
    </Tabs>
    <ReportSendDialog open={composer.receiptOpen} sendState={sendState} sendError={sendError} draft={draft} receipt={shownReceipt} target={target} byOther={senders === undefined}
      onClose={() => composer.setReceiptOpen(false)} onRetry={() => void composer.send()} />
  </>;
}
