import { useState, type ReactNode } from 'react';
import { useTranslation } from '../../i18n/react';
import { Button, Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle, Input, Switch, ToggleGroup, ToggleGroupItem, shellConfig } from '../../shell';
import { api } from '../../api/client';
import type { BoxSummary, Publish, PublishSettings, ReportMode, RewardKind } from '../../api/types';
import { boxTitle } from '../../lib/boxStatus';
import { canNativeShare, shareNative } from '../../host/media';
import { copyText } from '../common/CopyBlock';

// PublishSheet — "Send out for testing" on the box page: one block for people, one for AI, one for reports (rows inside a block have no dividers, only blocks are separated); pressing "Send out" gives a link.
// Pressing it again once sent: opens with the current settings, to change and send again (same link). After sending, the same sheet shows the link: the system share sheet on phones, copy on computers.

const DEFAULTS: PublishSettings = { humans: 5, rewardKind: 'none', rewardAmount: 0, ais: 5, aiAuto: false, reportMode: 'pick' };
const DEFAULT_AMOUNT: Record<Exclude<RewardKind, 'none'>, number> = { points: 200, cash: 300 };

function Stepper({ value, min, max, onChange, label }: { value: number; min: number; max: number; onChange: (value: number) => void; label: string }) {
  return <div className="flex items-center rounded-lg border border-border" role="group" aria-label={label}>
    <button type="button" className="flex h-9 w-10 items-center justify-center text-lg disabled:opacity-40" disabled={value <= min} onClick={() => onChange(value - 1)} aria-label="−">−</button>
    <span className="w-9 border-x border-border text-center text-sm font-medium tabular-nums" aria-live="polite">{value}</span>
    <button type="button" className="flex h-9 w-10 items-center justify-center text-lg disabled:opacity-40" disabled={value >= max} onClick={() => onChange(value + 1)} aria-label="+">+</button>
  </div>;
}

function Line({ label, hint, children }: { label: string; hint?: string; children: ReactNode }) {
  return <div className="flex min-h-12 items-center justify-between gap-3">
    <span className="flex min-w-0 flex-col"><span className="text-sm">{label}</span>{hint && <span className="text-xs text-muted-foreground">{hint}</span>}</span>
    {children}
  </div>;
}

function Block({ title, children }: { title: string; children: ReactNode }) {
  return <section className="flex flex-col py-3 first:pt-0 [&+&]:border-t [&+&]:border-border">
    <h3 className="text-xs font-semibold text-muted-foreground">{title}</h3>
    {children}
  </section>;
}

export function PublishSheet({ box, token, current, open, onClose, onPublished }: {
  box: BoxSummary; token: string; current: Publish | null; open: boolean; onClose: () => void; onPublished: (publish: Publish) => void;
}) {
  const { t } = useTranslation();
  const [settings, setSettings] = useState<PublishSettings>(() => current ? {
    humans: current.humans, rewardKind: current.rewardKind, rewardAmount: current.rewardAmount, ais: current.ais, aiAuto: current.aiAuto, reportMode: current.reportMode,
  } : DEFAULTS);
  const [link, setLink] = useState('');
  const [busy, setBusy] = useState(false), [error, setError] = useState(''), [note, setNote] = useState('');
  const set = (change: Partial<PublishSettings>) => setSettings((value) => ({ ...value, ...change }));
  const setReward = (kind: RewardKind) => set({ rewardKind: kind, rewardAmount: kind === 'none' ? 0 : settings.rewardKind === kind ? settings.rewardAmount : DEFAULT_AMOUNT[kind] });
  const valid = settings.humans + settings.ais > 0 && (settings.rewardKind === 'none' || settings.rewardAmount > 0);
  const send = async () => {
    if (busy || !valid) return;
    setBusy(true); setError('');
    try {
      const state = await api.sendOutPublish(token, box.id, settings);
      if (state.publish) { setLink(state.publish.link || ''); onPublished(state.publish); }
    } catch (err) {
      const status = (err as { status?: number }).status;
      setError(status === 402 ? t('publishNotEnoughPoints') : err instanceof Error ? err.message : t('reviewSaveFailed'));
    } finally { setBusy(false); }
  };
  const share = async () => {
    if (canNativeShare) {
      try { await shareNative({ title: boxTitle(box, box.id), url: link }); return; } catch (err) {
        if ((err instanceof Error && err.name === 'AbortError') || /cancel/i.test(err instanceof Error ? err.message : String(err))) return;
      }
    }
    setNote(t(await copyText(link) ? 'publishCopied' : 'publishCopyFailed'));
  };
  const copy = async () => setNote(t(await copyText(link) ? 'publishCopied' : 'publishCopyFailed'));
  return <Dialog open={open} onOpenChange={(next) => { if (!next && !busy) onClose(); }}>
    <DialogContent className="gap-0 sm:max-w-md" data-testid={link ? 'publish-link' : 'publish-sheet'}>
      {link ? <>
        <DialogHeader><DialogTitle>{t('publishSentTitle')}</DialogTitle><DialogDescription>{t('publishSentHint')}</DialogDescription></DialogHeader>
        <p className="mt-3 break-all rounded-lg bg-muted p-3 text-[13px]" data-testid="publish-link-url">{link}</p>
        {note && <p className="mt-2 text-sm text-muted-foreground" role="status">{note}</p>}
        <div className="mt-4 flex gap-3">
          <Button variant="outline" className="h-11 flex-1" onClick={() => void copy()} data-testid="publish-copy">{t('publishCopy')}</Button>
          <Button className="h-11 flex-1" onClick={() => void share()} data-testid="publish-share">{t('publishShare')}</Button>
        </div>
      </> : <>
        <DialogHeader className="pb-3"><DialogTitle>{t('publishTitle')}</DialogTitle><DialogDescription className="sr-only">{t('publishTitle')}</DialogDescription></DialogHeader>
        <Block title={t('publishHumans')}>
          <Line label={t('publishCount')}><Stepper label={t('publishHumans')} value={settings.humans} min={0} max={100} onChange={(humans) => set({ humans })} /></Line>
          <Line label={t('publishReward')}>
            <ToggleGroup type="single" value={settings.rewardKind} onValueChange={(next) => { if (next) setReward(next as RewardKind); }} aria-label={t('publishReward')}>
              {(shellConfig.rewards ?? ['none', 'points', 'cash'] as const).map((kind) => <ToggleGroupItem key={kind} value={kind} className="h-9 px-3 text-[13px]" data-testid={`publish-reward-${kind}`}>{t(`publishReward_${kind}`)}</ToggleGroupItem>)}
            </ToggleGroup>
          </Line>
          {settings.rewardKind !== 'none' && <Line label={t('publishPerPerson')}>
            <span className="flex items-center gap-2 text-sm">
              {settings.rewardKind === 'cash' && <span>{shellConfig.cashSign}</span>}
              <Input type="number" inputMode="numeric" min={1} className="h-9 w-24 rounded-lg" value={settings.rewardAmount || ''} onChange={(e) => set({ rewardAmount: Math.max(0, Math.floor(Number(e.target.value) || 0)) })} data-testid="publish-reward-amount" />
              {settings.rewardKind === 'points' && <span>{t('publishPointsUnit')}</span>}
            </span>
          </Line>}
        </Block>
        <Block title="AI">
          <Line label={t('publishCount')}><Stepper label="AI" value={settings.ais} min={0} max={10} onChange={(ais) => set({ ais })} /></Line>
          <Line label={t('publishAiAuto')} hint={t('publishAiAutoHint', { count: settings.ais })}>
            <Switch checked={settings.aiAuto} disabled={settings.ais === 0} onCheckedChange={(aiAuto: boolean) => set({ aiAuto })} aria-label={t('publishAiAuto')} data-testid="publish-ai-auto" />
          </Line>
        </Block>
        <Block title={t('publishReport')}>
          <ToggleGroup type="single" value={settings.reportMode} onValueChange={(next) => { if (next) set({ reportMode: next as ReportMode }); }} className="mt-2 self-start" aria-label={t('publishReport')}>
            {(['pick', 'direct'] as const).map((mode) => <ToggleGroupItem key={mode} value={mode} className="h-9 px-3 text-[13px]" data-testid={`publish-report-${mode}`}>{t(`publishReport_${mode}`)}</ToggleGroupItem>)}
          </ToggleGroup>
        </Block>
        {error && <p role="alert" className="mt-2 rounded-lg bg-destructive/10 p-3 text-sm text-destructive-text">{error}</p>}
        <Button className="mt-4 h-11" disabled={busy || !valid} onClick={() => void send()} data-testid="publish-submit">{t('publishSubmit')}</Button>
      </>}
    </DialogContent>
  </Dialog>;
}

// publishSummary — the numbers on that row of the box page: reports back from how many people, how many AI testers finished (still running ones show as testing)
export function publishSummary(t: (key: string, values?: Record<string, unknown>) => string, publish: Publish): string {
  const parts: string[] = [];
  if (publish.humans > 0) parts.push(t('publishSummaryHumans', { done: publish.humansDone, total: publish.humans }));
  if (publish.ais > 0) parts.push(t(publish.aisTesting > 0 ? 'publishSummaryAITesting' : 'publishSummaryAI', { done: publish.aisDone, total: publish.ais }));
  return parts.join(' · ');
}
