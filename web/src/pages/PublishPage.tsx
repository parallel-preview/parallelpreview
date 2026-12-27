import { useCallback, useEffect, useState } from 'react';
import { useTranslation } from '../i18n/react';
import { Button, Tabs, TabsContent, TabsList, TabsTrigger, iconRegistry, recordingTime, reportDraftKey, updateReportDraft, useReportDraft } from '../shell';
import { api } from '../api/client';
import type { BoxSummary, PublishFinding, PublishState, PublishTester, SentReport } from '../api/types';
import { BoxPageBar } from '../components/boxes/BoxPageBar';
import { SentReportContent } from '../components/boxes/SentReportContent';
import { reportContents } from '../components/boxes/ReportDelivery';
import { boxTitle } from '../lib/boxStatus';
import { boxPublishPath, closeLayer, navigate } from '../lib/router';
import { useAuthStore } from '../stores/authStore';
import { canNativeShare, shareNative } from '../host/media';
import { copyText } from '../components/common/CopyBlock';
import { LoadingSpinner } from '../components/common/LoadingSpinner';
import { SelfTestView } from '../components/boxes/SelfTestView';
import { ImageLightbox } from '../components/boxes/ImageLightbox';
import type { SelfTest } from '../lib/selfTest';

const NextIcon = iconRegistry['chevron-right'] ?? (() => null);
const ShareIcon = iconRegistry['share'] ?? (() => null);
const CheckIcon = iconRegistry['check'] ?? (() => null);

// PublishPage: tests sent out (/box/:id/publish): Human and AI tabs, one card per tester. A human's raw report is long, so the AI first condenses it into
// "captured screen + one line to change"; items to change go via "Add to report" into "Your report" under the box page's human review (this device's report draft, the same one as your own circles),
// sent with the usual "Ask AI to fix"; when reports are set to go straight to the AI, this just says it went to the AI. "View raw report" shows the original.
// Humans with a reward also get "Accept / Decline", which only decides the reward. For cash, the tester's account is visible only after accepting; you transfer it yourself and press Paid.

const POLL_MS = 5_000;

function testerName(t: (key: string, values?: Record<string, unknown>) => string, tester: PublishTester, n: number): string {
  if (tester.kind === 'ai') return tester.persona?.title ? `AI ${n} · ${tester.persona.title}` : `AI ${n}`;
  return tester.name || t('reportFromGuestNumber', { n });
}

// findingLabel: the source written under an item added to the report: whose, which second of the recording, or which step of the AI
function findingLabel(t: (key: string, values?: Record<string, unknown>) => string, who: string, finding: PublishFinding): string {
  const source = finding.source;
  if (source.kind === 'recording' && source.atMs != null) return `${who} · ${t('publishFromRecording', { at: recordingTime(source.atMs) })}`;
  if (source.kind === 'step' && source.step != null) return `${who} · ${t('selfTestStep', { n: source.step })}`;
  return who;
}

function findingNoteId(finding: PublishFinding): string { return `finding-${finding.id}`; }

// usePublish: the box's latest test sent out; not read when enabled is false (people who came in via a link)
export function usePublish(token: string, boxId: string, enabled = true) {
  const [state, setState] = useState<PublishState | null>(null);
  const reload = useCallback(async () => { if (enabled) setState(await api.publish(token, boxId)); }, [token, boxId, enabled]);
  useEffect(() => { reload().catch(() => setState({ publish: null, testers: [] })); }, [reload]);
  // Reload every 5 seconds while someone is sending back or the AI is condensing or testing
  const working = !!state?.publish && !state.publish.closedAt;
  useEffect(() => {
    if (!working) return;
    const id = window.setInterval(() => { reload().catch(() => { /* read again next round */ }); }, POLL_MS);
    return () => window.clearInterval(id);
  }, [working, reload]);
  return { state, setState, reload };
}

export function PublishPage({ box, token }: { box: BoxSummary; token: string }) {
  const { t } = useTranslation();
  const { state, setState } = usePublish(token, box.id);
  const tenantId = useAuthStore((s) => s.session?.user.tenantId || '');
  const draftKey = reportDraftKey(tenantId, box.id);
  const draft = useReportDraft(draftKey);
  const [tab, setTab] = useState<'human' | 'ai'>('human');
  const [busy, setBusy] = useState(''), [error, setError] = useState(''), [note, setNote] = useState('');
  const back = () => { if (!closeLayer()) navigate(`/box/${encodeURIComponent(box.id)}`, { replace: true }); };
  const publish = state?.publish;
  const added = new Set(draft?.notes.map((item) => item.id) || []);
  const act = async (id: string, fn: () => Promise<PublishState | void>) => {
    if (busy) return;
    setBusy(id); setError('');
    try { const next = await fn(); if (next) setState(next); } catch (err) { setError(err instanceof Error ? err.message : t('reviewSaveFailed')); }
    finally { setBusy(''); }
  };
  // Add to report: that screen and line become one item in "Your report", with the source saying whose and which second of the recording
  const addFinding = (who: string, finding: PublishFinding) => act(finding.id, async () => {
    const image = finding.imageUrl ? await fetch(finding.imageUrl).then((res) => res.ok ? res.blob() : undefined).catch(() => undefined) : undefined;
    await updateReportDraft(draftKey, (current) => current.notes.some((item) => item.id === findingNoteId(finding)) ? current : ({
      ...current, reviewId: current.reviewId || box.review?.id,
      notes: [...current.notes, { id: findingNoteId(finding), text: finding.text, source: { kind: 'attachment', label: findingLabel(t, who, finding) }, ...(image ? { image } : {}) }],
    }));
  });
  const share = async () => {
    const link = publish?.link || '';
    if (!link) return;
    if (canNativeShare) {
      try { await shareNative({ title: boxTitle(box, box.id), url: link }); return; } catch (err) {
        if ((err instanceof Error && err.name === 'AbortError') || /cancel/i.test(err instanceof Error ? err.message : String(err))) return;
      }
    }
    setNote(t(await copyText(link) ? 'publishCopied' : 'publishCopyFailed'));
  };
  const humans = state?.testers.filter((tester) => tester.kind === 'human') || [];
  const ais = state?.testers.filter((tester) => tester.kind === 'ai') || [];
  // Humans without a name are numbered in the order they sent; AIs in their listed order
  const order = (list: PublishTester[]) => new Map([...list].reverse().map((tester, i) => [tester.id, i + 1]));
  const humanOrder = order(humans.filter((tester) => !tester.name)), aiOrder = order(ais);
  const renderTester = (tester: PublishTester) => {
    const who = testerName(t, tester, (tester.kind === 'ai' ? aiOrder : humanOrder).get(tester.id) || 1);
    const rewarded = tester.kind === 'human' && publish && publish.rewardKind !== 'none';
    return <article key={tester.id} className="flex flex-col gap-3 rounded-xl bg-card p-4 shadow-[0_1px_4px_color-mix(in_oklab,var(--foreground)_18%,transparent)]" data-testid="publish-tester">
      <div className="flex items-center gap-2">
        <h3 className="min-w-0 flex-1 truncate text-sm font-semibold">{who}</h3>
        {rewarded && <span className="shrink-0 text-xs text-muted-foreground">{t(publish.rewardKind === 'points' ? 'publishRewardPointsAmount' : 'publishRewardCashAmount', { amount: publish.rewardAmount })}</span>}
      </div>
      {tester.status === 'organizing' || tester.status === 'testing'
        ? <p className="flex items-center gap-2 text-sm text-muted-foreground" role="status"><LoadingSpinner className="size-4" />{t(tester.status === 'testing' ? 'publishAITesting' : 'publishOrganizing')}</p>
        : tester.status === 'failed' ? <p className="text-sm text-amber-700 dark:text-amber-300" role="status">{t('publishOrganizeFailed')}</p>
        : <p className="text-xs text-muted-foreground">{t('publishOrganized', { count: tester.findings.length })}</p>}
      {tester.findings.map((finding) => {
        const isAdded = added.has(findingNoteId(finding));
        return <div key={finding.id} className="flex items-start gap-3" data-testid="publish-finding">
          {finding.imageUrl && <img src={finding.imageUrl} alt="" className="h-32 w-16 shrink-0 rounded-lg bg-muted object-cover object-top" />}
          <div className="flex min-w-0 flex-1 flex-col items-start gap-2">
            <p className="break-words text-sm leading-6">{finding.text}</p>
            {publish?.reportMode === 'direct'
              ? <p className="text-xs text-muted-foreground">{t('publishSentToAI')}</p>
              : <Button variant="outline" size="sm" disabled={isAdded || busy === finding.id} onClick={() => void addFinding(who, finding)} data-testid="publish-add-finding">
                {isAdded ? <><CheckIcon className="size-4" />{t('publishAdded')}</> : t('publishAddToReport')}
              </Button>}
          </div>
        </div>;
      })}
      {tester.hasRaw && <button type="button" className="flex min-h-11 items-center justify-between border-t border-border pt-2 text-sm" onClick={() => navigate(boxPublishPath(box.id, tester.id))} data-testid="publish-open-raw">
        {t(tester.kind === 'ai' ? 'publishAIProcess' : 'publishRawReport')}<NextIcon className="size-4 text-muted-foreground" />
      </button>}
      {rewarded && <Decision tester={tester} busy={busy === tester.id} amount={publish.rewardAmount} kind={publish.rewardKind === 'cash' ? 'cash' : 'points'}
        onDecide={(accept) => act(tester.id, () => api.decideTester(token, box.id, tester.id, accept))}
        onPaid={() => act(tester.id, () => api.markTesterPaid(token, box.id, tester.id))} />}
    </article>;
  };
  return <div className="flex h-full flex-col bg-background" data-testid="publish-page">
    <BoxPageBar title={t('publishPageTitle')} status={boxTitle(box, box.id)} onBack={back}
      actions={publish?.link && <button type="button" className="flex size-11 items-center justify-center rounded-lg hover:bg-muted" aria-label={t('publishShare')} onClick={() => void share()} data-testid="publish-page-share"><ShareIcon className="size-5" /></button>} />
    <div className="min-h-0 flex-1 overflow-y-auto" style={{ paddingBottom: 'var(--app-inset-bottom)' }}><div className="mx-auto flex max-w-3xl flex-col gap-4 px-4 pb-4 pt-2 sm:px-6">
      {note && <p className="text-sm text-muted-foreground" role="status">{note}</p>}
      {error && <p role="alert" className="rounded-lg bg-destructive/10 p-3 text-sm text-destructive-text">{error}</p>}
      {!state ? <LoadingSpinner className="mx-auto mt-10 size-6" /> : !publish ? <p className="mt-10 text-center text-sm text-muted-foreground">{t('publishNone')}</p>
        : <Tabs value={publish.humans === 0 ? 'ai' : publish.ais === 0 ? 'human' : tab} onValueChange={(value) => setTab(value as 'human' | 'ai')} className="gap-4">
          <TabsList aria-label={t('publishPageTitle')}>
            {publish.humans > 0 && <TabsTrigger value="human" data-testid="publish-tab-human">{t('publishTabHumans', { done: publish.humansDone, total: publish.humans })}</TabsTrigger>}
            {publish.ais > 0 && <TabsTrigger value="ai" data-testid="publish-tab-ai">{t('publishTabAI', { done: publish.aisDone, total: publish.ais })}</TabsTrigger>}
          </TabsList>
          <TabsContent value="human" className="flex flex-col gap-4">
            {humans.length ? humans.map(renderTester) : <p className="text-sm text-muted-foreground">{t('publishNoHumansYet')}</p>}
          </TabsContent>
          <TabsContent value="ai" className="flex flex-col gap-4">
            {ais.length ? ais.map(renderTester) : <p className="text-sm text-muted-foreground">{t('publishNoAIYet')}</p>}
          </TabsContent>
        </Tabs>}
    </div></div>
  </div>;
}

// Decision: a human with a reward: undecided shows "Decline / Accept"; after accepting, whether the credits were given, or for cash, the account and "Paid"
function Decision({ tester, kind, amount, busy, onDecide, onPaid }: {
  tester: PublishTester; kind: 'points' | 'cash'; amount: number; busy: boolean; onDecide: (accept: boolean) => void; onPaid: () => void;
}) {
  const { t } = useTranslation();
  // While condensing, wait for it to finish before deciding; if condensing failed, decide from the raw report
  const organizing = tester.status === 'organizing';
  if (!tester.decision) return <div className="flex gap-3">
    <Button variant="outline" className="h-11 flex-1" disabled={busy || organizing} onClick={() => onDecide(false)} data-testid="publish-reject">{t('publishReject')}</Button>
    <Button className="h-11 flex-1" disabled={busy || organizing} onClick={() => onDecide(true)} data-testid="publish-accept">{t('publishAccept')}</Button>
  </div>;
  if (tester.decision === 'rejected') return <p className="text-sm text-muted-foreground">{t('publishRejected')}</p>;
  if (kind === 'points') return <p className="text-sm text-muted-foreground">{t(tester.rewarded ? 'publishAcceptedPoints' : 'publishAcceptedWaitClaim', { amount })}</p>;
  if (tester.rewarded) return <p className="text-sm text-muted-foreground">{t('publishPaidDone')}</p>;
  if (!tester.account) return <p className="text-sm text-muted-foreground">{t('publishAcceptedWaitAccount')}</p>;
  return <div className="flex flex-col gap-3" data-testid="publish-account">
    <p className="text-sm text-muted-foreground">{t('publishAccepted')}</p>
    <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1 rounded-xl bg-muted p-3 text-sm">
      <dt className="text-muted-foreground">{t('publishAccountName')}</dt><dd className="break-all">{tester.account.name}</dd>
      <dt className="text-muted-foreground">{t('publishAccountBank')}</dt><dd className="break-all">{tester.account.bank}</dd>
      <dt className="text-muted-foreground">{t('publishAccountNumber')}</dt><dd className="break-all font-mono">{tester.account.number}</dd>
    </dl>
    <Button className="h-11" disabled={busy} onClick={onPaid} data-testid="publish-paid">{t('publishPaid')}</Button>
  </div>;
}

// TesterRawPage: one tester's raw record. For a human, the raw report they sent, in the order sent (the same look as reports sent now: circles, recording, transcript);
// for an AI, how it tested this round, laid out like the box page's AI self-test (SelfTestView): one step per row with screenshot, title and explanation; tap a screenshot to enlarge.
export function TesterRawPage({ box, token, testerId }: { box: BoxSummary; token: string; testerId: string }) {
  const { t } = useTranslation();
  const { state } = usePublish(token, box.id);
  const tester = state?.testers.find((item) => item.id === testerId);
  const ai = tester?.kind === 'ai';
  const [reports, setReports] = useState<SentReport[] | null>(null), [failed, setFailed] = useState(false);
  const [viewing, setViewing] = useState('');
  useEffect(() => { if (tester && !ai) api.testerReports(token, box.id, testerId).then((res) => setReports(res.reports), () => setFailed(true)); }, [token, box.id, testerId, !!tester, ai]); // eslint-disable-line react-hooks/exhaustive-deps
  const testers = state?.testers.filter((item) => ai ? item.kind === 'ai' : item.kind === 'human' && !item.name) || [];
  const n = [...testers].reverse().findIndex((item) => item.id === testerId) + 1;
  const name = tester ? testerName(t, tester, n || 1) : '';
  const back = () => { if (!closeLayer()) navigate(boxPublishPath(box.id), { replace: true }); };
  const test: SelfTest | null = tester && ai ? {
    key: tester.id, at: tester.createdAt, title: tester.persona?.goal || '', setup: tester.persona?.who || '',
    steps: (tester.steps || []).filter((step) => step.imageUrl).map((step, index) => ({ title: step.title, text: step.text ? [step.text] : [], image: step.imageUrl || '', looks: [], width: step.width, height: step.height, index })),
  } : null;
  return <div className="flex h-full flex-col bg-background" data-testid="tester-raw-page">
    <BoxPageBar title={name ? t(ai ? 'publishAIProcessTitle' : 'publishRawTitle', { name }) : t('publishRawReport')} status={boxTitle(box, box.id)} onBack={back} />
    <div className="min-h-0 flex-1 overflow-y-auto" style={{ paddingBottom: 'var(--app-inset-bottom)' }}><div className="mx-auto flex max-w-3xl flex-col gap-8 px-4 py-4 sm:px-6">
      {test ? <SelfTestView test={test} onOpenStep={(step) => setViewing(step.image)} />
        : failed ? <p role="alert" className="text-sm text-destructive-text">{t('reviewSaveFailed')}</p>
        : !reports ? <LoadingSpinner className="mx-auto mt-10 size-6" />
        : reports.map((report) => <section key={report.id} className="flex flex-col gap-3" data-testid="tester-raw-report">
          <p className="text-sm text-muted-foreground">{reportContents(t, report.notes?.length || 0, report.recordings?.length || 0)}</p>
          {report.text && <p className="whitespace-pre-wrap break-words rounded-lg bg-muted p-3 text-sm">{report.text}</p>}
          <SentReportContent report={report} />
        </section>)}
    </div></div>
    {viewing && <ImageLightbox url={viewing} zoomable onClose={() => setViewing('')} />}
  </div>;
}
