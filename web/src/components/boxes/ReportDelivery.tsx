import { useTranslation } from '../../i18n/react';
import { Button, iconRegistry } from '../../shell';
import { openExternal } from '../../lib/platform';
import { conversationApps, conversationUrl } from '../../lib/conversationApps';
import type { ReportReceipt, TesterReceipt } from '../../lib/reports';
import { useReportReceipt, type ReportTarget } from '../../lib/useReportReceipt';
import { LoadingSpinner } from '../common/LoadingSpinner';

const ReceivedIcon = iconRegistry['circle-check'] ?? (() => null);
const WaitingIcon = iconRegistry['clock'] ?? (() => null);

// reportContents — what a report contains: how many circles, how many recordings; items with none are left out.
export function reportContents(t: (key: string, values?: Record<string, unknown>) => string, notes: number, recordings: number): string {
  return [notes ? t('reportNotesCount', { count: notes }) : '', recordings ? t('reportRecordingsCount', { count: recordings }) : ''].filter(Boolean).join(' · ');
}

// The receipt only says where the feedback went and what happens next. Until it reaches the AI it follows the delivery progress (saved, waiting for the original conversation to read it; delivered, waiting for the AI to read it; no receipt read yet means not confirmed), on an orange background;
// a feedback card being posted into the conversation is neutral; posted into the conversation or received is green with a check mark.
// ChatGPT and Claude on the web paste feedback back through the feedback card in the conversation (control's feedback card), and the card can only post while that conversation is open:
// when the card isn't open, a block under the "what happens next" line says it will be posted once the conversation is open, with a button to open that AI; people with a shared link (byOther) can't open someone else's conversation, so they don't get this block.
export function ReportDelivery({ receipt, target, byOther = false }: { receipt: ReportReceipt; target: ReportTarget; byOther?: boolean }) {
  return receipt.tester ? <TesterDelivery receipt={receipt} tester={receipt.tester} /> : <AiDelivery receipt={receipt} target={target} byOther={byOther} />;
}

function receiptContents(t: (key: string, values?: Record<string, unknown>) => string, language: string, receipt: ReportReceipt): string {
  return [reportContents(t, receipt.noteCount, receipt.recordingCount), new Date(receipt.at).toLocaleTimeString(language, { hour: 'numeric', minute: '2-digit' })].filter(Boolean).join(' · ');
}

// Sent from a link handed out for testing: once control stores the report it has reached the person who sent the test, without going through the AI; when there is a reward, say what the tester gets once it is accepted
function TesterDelivery({ receipt, tester }: { receipt: ReportReceipt; tester: TesterReceipt }) {
  const { t, i18n } = useTranslation();
  return <div className="flex flex-col gap-3" data-testid="report-delivery" data-report-id={receipt.id}>
    <p role="status" className="flex items-center gap-2 rounded-lg bg-green-500/10 px-3 py-2 text-sm font-medium text-green-800 dark:text-green-400">
      <ReceivedIcon className="size-4 shrink-0" />{t('testerSentNone')}
    </p>
    <p className="text-sm text-muted-foreground">{receiptContents(t, i18n.language, receipt)}</p>
    {receipt.text && <p className="max-h-32 overflow-y-auto whitespace-pre-wrap break-words rounded-lg bg-muted p-3 text-sm">{receipt.text}</p>}
    {tester.rewardKind !== 'none' && <p className="text-sm leading-6" data-testid="report-next">{t(tester.rewardKind === 'points' ? 'testerSentPoints' : 'testerSentCash', { amount: tester.rewardAmount })}</p>}
  </div>;
}

function AiDelivery({ receipt, target, byOther }: { receipt: ReportReceipt; target: ReportTarget; byOther: boolean }) {
  const { t, i18n } = useTranslation();
  const { status, unavailable } = useReportReceipt(receipt, target);
  const received = status?.dispatchState === 'read' || status?.dispatchState === 'tool_delivered' || (!status && !!receipt.deliveredAt);
  const conversation = unavailable ? undefined : status?.conversation;
  const name = (conversation && conversationApps[conversation.client]?.name) || t('reportConversationAi');
  const url = conversation && !byOther ? conversationUrl(conversation.client) : undefined;
  const card = !conversation || received ? '' : conversation.sentAt ? 'reportCardSent' : conversation.cardOpen ? 'reportCardSending' : url ? 'reportCardWaiting' : '';
  const pending = unavailable ? 'reportReceiptUnknown' : status?.dispatchState === 'host_accepted' ? 'reportDispatched' : status || receipt.deliveredAt === null ? 'reportAwaitingAI' : 'reportReceiptUnknown';
  const title = received ? 'reportReceived' : card === 'reportCardSent' || card === 'reportCardSending' ? `${card}Title` : pending;
  const next = received ? 'reportReceivedNext' : card === 'reportCardSent' || card === 'reportCardSending' ? `${card}Hint` : 'reviewPublicSentNext';
  const arrived = received || card === 'reportCardSent';
  const Icon = arrived ? ReceivedIcon : card === 'reportCardSending' ? LoadingSpinner : WaitingIcon;
  const tone = arrived ? 'bg-green-500/10 text-green-800 dark:text-green-400' : card === 'reportCardSending' ? 'bg-muted text-foreground' : 'bg-amber-500/10 text-amber-800 dark:text-amber-300';
  return <div className="flex flex-col gap-3" data-testid="report-delivery" data-report-id={receipt.id}>
    <p role="status" className={`flex items-center gap-2 rounded-lg px-3 py-2 text-sm font-medium ${tone}`}>
      <Icon className="size-4 shrink-0" />{t(title, { name })}
    </p>
    <p className="text-sm text-muted-foreground">{receiptContents(t, i18n.language, receipt)}</p>
    {receipt.text && <p className="max-h-32 overflow-y-auto whitespace-pre-wrap break-words rounded-lg bg-muted p-3 text-sm">{receipt.text}</p>}
    <p className="text-sm leading-6" data-testid="report-next">{t(next, { name })}</p>
    {card === 'reportCardWaiting' && url && <div className="flex flex-col gap-2" data-testid="report-open-conversation-block">
      <p className="text-sm leading-6">{t('reportCardWaitingHint', { name })}</p>
      <Button variant="outline" className="h-11 self-start compact-layout:self-stretch" data-testid="report-open-conversation" onClick={() => openExternal(url)}>{t('reportOpenConversation', { name })}</Button>
    </div>}
  </div>;
}
