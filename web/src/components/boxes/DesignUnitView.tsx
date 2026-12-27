import { useMemo, useState, type ReactNode } from 'react';
import { useTranslation } from '../../i18n/react';
import {
  Button, Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle, NativeSelect, ToggleGroup, ToggleGroupItem,
  editReportNote, grantVoiceConsent, hasVoiceConsent, iconRegistry, readReportDraft, reportDraftKey, updateReportDraft, useReportDraft, voice,
} from '../../shell';
import { DraftCanvas, readMark, type DraftCanvasHost, type DraftDictationHook, type DraftSentReport, type DraftVersionView } from '@parallelpreview/review/draft-canvas';
import { GuestNameField, RecordingDraft, ReportSendDialog } from './ReportDrafts';
import { ReportDelivery } from './ReportDelivery';
import { SentReportContent } from './SentReportContent';
import { speechAvailable, useVoiceDictation } from '../../lib/voice/useVoiceDictation';
import { boxScreen } from '../../lib/voice/polish';
import { boxTitle } from '../../lib/boxStatus';
import { designReportLabel, designTopics, topicVersions } from '../../lib/designs';
import { isDesignFinal, setDesignFinal, useDesignLocal } from '../../lib/designLocal';
import { reportReceipts, withSentReceipt } from '../../lib/reviewRounds';
import { guestNumbers, senderLabel } from '../../lib/reportSender';
import { useDesignMessages } from '../../lib/useDesigns';
import { useReportComposer } from '../../lib/useReportComposer';
import type { ReportTarget } from '../../lib/useReportReceipt';
import { closeLayer, pushLayer } from '../../lib/router';
import type { BoxSummary, Design } from '../../api/types';

// Older app shells may lack this icon name: draw nothing
const PhotoIcon: (typeof iconRegistry)['photo'] = iconRegistry.photo ?? (() => null);

// The canvas draws with this app's components and writes this app's report drafts
const canvasHost: DraftCanvasHost = {
  Button, Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle, NativeSelect, ToggleGroup, ToggleGroupItem,
  icons: iconRegistry, DictationBar: voice.DictationBar,
  useReportDraft, readReportDraft, updateReportDraft, editReportNote, hasVoiceConsent, grantVoiceConsent,
};

// DesignUnitView: one draft. The design page (pages/DesignPage.tsx), the signed-out public page (PublicDesignPage) and the draft
// section of the box page are all this block.
//   The screen is the draft canvas (@parallelpreview/review/draft-canvas): open it and circle, all screens at once or one by one.
//   What this block adds to it:
//     Versions   every version of the design; comments live in this device's report draft, one per design (keyed by design id), so
//                the box page and the design page share one draft.
//     Sending    this design's API (/v1/designs/<dsg_...>/reports), with the same result box and delivery status as reports on a box.
//     Sent ones  GET /v1/designs/<dsg_...>/messages. The account that drew it sees everyone's, labelled with the sender; others only
//                see their own.
//   Final: a button only the account that drew it has (manage); it toggles without asking, so a mistake can be undone right away.
//   Final designs aren't on the home page; a new version from the AI makes it not final again.
//   Anyone with the link can give feedback: other accounts and signed-out people (empty token) circle, talk and write too, and it goes
//   to the AI that drew it. Signed-out people can leave a name, and their speech uses this design's voice token.

interface Props {
  // Only in the box page section: speech-to-text gets this box's name and purpose
  box?: BoxSummary;
  token: string;
  // Whose storage the report draft lives under (the same person as the box page)
  owner: string;
  designs: Design[] | null;
  failed: boolean;
  onRetry: () => void;
  topic: string;
  onTopicChange: (topic: string) => void;
  // The design page's and public page's own title bar: controls holds the canvas's version, view and tools, final the final button,
  // state "Final" or "Not final". Narrow windows only get heading (topic and version, tapped for the menu); the rest is in the menu.
  // When absent (box page) the canvas has its own row, starting with the draft's name or the dropdown to pick one
  bar?: (parts: { controls: ReactNode; heading: ReactNode; final: ReactNode; state: string }) => ReactNode;
  // The page's own items in the menu on narrow windows
  menu?: ReactNode;
  banner?: ReactNode;
  // The account that drew it
  manage?: boolean;
}

export function DesignUnitView(props: Props) {
  const { t } = useTranslation();
  const { designs, failed, onRetry, topic, bar } = props;
  const topics = useMemo(() => designTopics(designs || []), [designs]);
  const current = topics.find((item) => item.topic === topic) || topics[0];
  const versions = useMemo(() => current ? topicVersions(designs || [], current.topic) : [], [designs, current?.topic]);
  if (current && versions.length) return <DesignCanvas key={current.latest.designId} {...props} versions={versions} topics={topics.map((item) => item.topic)} current={current.topic} />;
  return <div className="flex min-h-0 flex-1 flex-col" data-testid="design-unit">
    {bar?.({ controls: null, heading: null, final: null, state: '' })}
    <div className="mx-auto flex w-full max-w-3xl flex-col gap-5 p-4 sm:p-6">
      {designs ? <div className="flex flex-col items-center gap-2 rounded-[12px] bg-card px-6 py-12 text-center" data-testid="design-unit-empty">
        <PhotoIcon className="size-8 text-muted-foreground" />
        <div className="text-[14px] font-medium">{t('designUnitEmpty_draft')}</div>
        <div className="max-w-sm text-[13px] text-muted-foreground">{t('designUnitEmptyHint_draft')}</div>
      </div>
      : failed ? <div role="alert" className="flex items-center gap-3 text-sm text-destructive">{t('authErrorNetwork')}<Button variant="ghost" onClick={onRetry}>{t('retry')}</Button></div>
      : <p role="status" className="text-sm text-muted-foreground">{t('loading')}</p>}
    </div>
  </div>;
}

function DesignCanvas({ box, token, owner, onTopicChange, bar, menu, banner, manage = true, versions, topics, current }: Props & { versions: Design[]; topics: string[]; current: string }) {
  const { t, i18n } = useTranslation();
  const latest = versions[versions.length - 1], designId = latest.designId;
  const target: ReportTarget = { kind: 'design', id: designId };
  const key = reportDraftKey(owner, designId);
  const sent = useDesignMessages(token, designId);
  const composer = useReportComposer({ token, target, draftKey: key, reviewId: latest.id, onSent: () => void sent.reload() });
  const boards = useMemo<DraftVersionView[]>(() => versions.map((design) => ({ id: design.id, version: design.version, note: design.note, boards: design.images })), [versions]);

  // Guests without a name are numbered by the order of their first report
  const numbers = useMemo(() => guestNumbers(sent.messages.map((message) => message.report)), [sent.messages]);
  const receipts = withSentReceipt(reportReceipts(sent.messages, 'design'), composer.receipt);
  const reports = receipts.map<DraftSentReport>((receipt) => {
    const report = sent.messages.find((message) => message.report?.id === receipt.id)?.report;
    // The AI drew a new version since: say which one instead of where the report got to
    const answered = versions.find((design) => Date.parse(design.createdAt) > Date.parse(receipt.at));
    const sender = manage ? senderLabel(report?.from, numbers, owner, t) : '';
    return {
      id: receipt.id, version: receipt.reviewId || '',
      // Without an overall comment the receipt's text is every note joined together, and the notes are listed by number already
      text: report ? report.text || '' : receipt.text,
      who: sender ? t('reportSentBy', { who: sender }) : undefined,
      notes: (report?.notes || []).map((note) => ({ id: note.id, text: note.text, mark: readMark(note.mark), image: note.image ? report?.files?.[note.image]?.url : undefined })),
      status: answered ? <p className="text-[13px] text-muted-foreground" data-testid="design-answered">{t('designAnswered', { n: answered.version })}</p>
        : <ReportDelivery receipt={{ ...receipt, text: '' }} target={target} byOther={!manage} />,
      extra: report?.recordings?.length ? <SentReportContent report={{ ...report, notes: [] }} /> : undefined,
    };
  });

  const screen = useMemo(() => ({ window: box ? boxTitle(box, box.id) : undefined, screen: boxScreen({ goal: box?.goal }) }), [box]);
  const useDictation = useMemo<DraftDictationHook | undefined>(() => speechAvailable() ? function useDraftDictation({ getInput, setInput }) {
    return useVoiceDictation({ sessionToken: token, designId, getInput, setInput, onSend: () => {}, polish: { context: () => screen } });
  } : undefined, [token, designId, screen]);

  const [finalBusy, setFinalBusy] = useState(false), [finalFailed, setFinalFailed] = useState(false);
  const isFinal = useDesignLocal((state) => isDesignFinal(latest, state.final));
  const toggleFinal = async () => {
    setFinalBusy(true); setFinalFailed(false);
    try { await setDesignFinal(token, latest, !isFinal); } catch { setFinalFailed(true); } finally { setFinalBusy(false); }
  };
  const finalProps = { disabled: finalBusy, onClick: () => void toggleFinal(), 'data-testid': 'design-final-toggle', 'data-final': isFinal, children: t(isFinal ? 'designUnfinalAction' : 'designFinalAction') };
  const final = manage && <Button variant="outline" size="sm" {...finalProps} />;
  const topicPicker = topics.length > 1 && <NativeSelect value={current} aria-label={t('boxUnit_draft')} className="max-w-64" onChange={(event) => onTopicChange(event.target.value)} data-testid="design-topic-trigger">{topics.map((item) => <option key={item} value={item}>{item}</option>)}</NativeSelect>;
  const state = manage ? t(isFinal ? 'designStateFinal' : 'designStateOpen') : '';
  const recordings = composer.draft?.recordings || [];

  return <>
    <DraftCanvas host={canvasHost} lang={i18n.language} versions={boards} draftKey={key}
      sourceLabel={(version, board) => designReportLabel((name, values) => t(name, values), versions.find((design) => design.id === version.id) || latest, board)}
      useDictation={useDictation} consentBody={t('voiceConsentBody')}
      sent={reports} sending={composer.busy} onSend={(text) => composer.send(text)}
      pending={recordings.length > 0 && recordings.map((recording) => <RecordingDraft key={recording.id} recording={recording} busy={composer.busy} onDelete={() => composer.deleteRecording(recording.id)} />)}
      onAttach={composer.attachImages} nameField={!token && <GuestNameField disabled={composer.busy} />}
      title={current}
      bar={bar && (({ controls, heading, latest: isLatest }) => bar({ controls, heading, final: !heading && isLatest && final, state }))}
      menu={(isLatest) => <>{isLatest && manage && <button type="button" className="draft-canvas-menu-row" {...finalProps} />}{menu}{topicPicker}</>}
      lead={topicPicker || <h2 className="min-w-0 truncate text-[15px] font-semibold" data-testid="design-topic">{current}</h2>}
      actions={(isLatest) => isLatest && final}
      banner={<>
        {banner}
        {finalFailed && <p role="alert" className="shrink-0 px-4 py-2 text-sm text-destructive" data-testid="design-final-error">{t('designFinalFailed')}</p>}
        {composer.draftError && <p role="alert" className="shrink-0 px-4 py-2 text-sm text-destructive">{composer.draftError}</p>}
      </>}
      layer={{ push: () => pushLayer(), close: closeLayer }} />
    {/* Once it arrives the list says so under that report; the result box is only for sending and failing */}
    <ReportSendDialog open={composer.receiptOpen && composer.sendState !== 'sent'} sendState={composer.sendState} sendError={composer.sendError} draft={composer.draft} target={target} byOther={!manage}
      receipt={receipts.find((receipt) => receipt.id === composer.receipt?.id) || composer.receipt}
      onClose={() => composer.setReceiptOpen(false)} onRetry={() => void composer.send(composer.draft?.text || '')} />
  </>;
}
