import { useEffect, useState } from 'react';
import { useTranslation } from '../../i18n/react';
import { Button, iconRegistry } from '../../shell';
import { closeLayer, pushLayer } from '../../lib/router';
import { useReviewTwin, type TwinPoints } from '../../lib/reviewTwin';
import type { ReportReceipt } from '../../lib/reports';
import type { TwinFinding } from '../../api/types';
import { LoadingSpinner } from '../common/LoadingSpinner';
import { ImageLightbox } from './ImageLightbox';
import { ReportDelivery } from './ReportDelivery';

const CheckIcon = iconRegistry.check ?? (() => null);

// TwinPicks: the top of an AI round: the points the review twin picked on that version. Tick the ones to change and
// send them; the rest are not sent. Afterwards each point says whether it went to the AI, with the delivery of that report.
export function TwinPicks({ twin, boxId, receipt, byOther }: { twin: TwinPoints; boxId: string; receipt?: ReportReceipt; byOther: boolean }) {
  const { t } = useTranslation();
  const { findings, open, see } = twin;
  const [viewing, setViewing] = useState('');
  useEffect(() => { if (open) see(); }, [open, see]);
  useEffect(() => {
    if (!viewing) return;
    const onPop = () => setViewing('');
    window.addEventListener('popstate', onPop);
    return () => window.removeEventListener('popstate', onPop);
  }, [viewing]);
  if (twin.status === 'testing') return <p role="status" className="flex items-center gap-2 text-sm text-muted-foreground" data-testid="twin-running"><LoadingSpinner className="size-4" />{t('twinRunning')}</p>;
  if (!findings.length) return null;
  const count = twin.ticked.length;
  const shown = twin.receipt || receipt;
  return <section className="flex flex-col gap-3" data-testid="twin-picks">
    <h2 className="font-semibold">{t('twinPicked', { count: findings.length })}</h2>
    <ul className="flex flex-col gap-3">
      {findings.map((finding) => <TwinPoint key={finding.id} finding={finding} open={open} busy={twin.sending} ticked={twin.ticked.includes(finding.id)}
        onToggle={() => twin.toggle(finding.id)} onView={() => { pushLayer(); setViewing(finding.imageUrl!); }} />)}
    </ul>
    {twin.error && <p role="alert" className="rounded-lg bg-destructive/10 p-3 text-sm text-destructive-text" data-testid="twin-send-error">{twin.error}</p>}
    {open && <Button className="h-11" disabled={!count || twin.sending} aria-busy={twin.sending} onClick={() => void twin.send()} data-testid="twin-send">
      {twin.sending && <LoadingSpinner />}{count ? t('twinSend', { count }) : t('twinSendNone')}
    </Button>}
    {/* The points above are what was sent: the receipt only says where they are */}
    {shown && <ReportDelivery receipt={{ ...shown, text: '', noteCount: 0 }} target={{ kind: 'box', id: boxId }} byOther={byOther} />}
    {viewing && <ImageLightbox url={viewing} zoomable onClose={() => { if (!closeLayer()) setViewing(''); }} />}
  </section>;
}

function TwinPoint({ finding, open, busy, ticked, onToggle, onView }: { finding: TwinFinding; open: boolean; busy: boolean; ticked: boolean; onToggle: () => void; onView: () => void }) {
  const { t } = useTranslation();
  const sent = finding.outcome === 'sent';
  const step = t('selfTestStep', { n: finding.step });
  const words = <span className="flex min-w-0 flex-1 flex-col gap-1">
    <span className="whitespace-pre-wrap break-words text-sm leading-6">{finding.text}</span>
    <span className="text-xs text-muted-foreground" data-testid="twin-point-state">{open ? step : `${step} · ${t(sent ? 'twinSent' : 'twinNotSent')}`}</span>
  </span>;
  return <li className={`flex items-start gap-3 rounded-xl bg-muted p-3${open || sent ? '' : ' opacity-60'}`} data-testid="twin-point">
    {finding.imageUrl && <button type="button" className="shrink-0 rounded-lg focus-visible:outline-2 focus-visible:outline-primary" aria-label={t('composerViewImage')} onClick={onView} data-testid="twin-point-image">
      <img src={finding.imageUrl} alt="" className="max-h-32 max-w-24 rounded-lg" />
    </button>}
    {open ? <label className="flex min-w-0 flex-1 cursor-pointer items-start gap-3">
      {words}
      <input type="checkbox" className="peer sr-only" checked={ticked} disabled={busy} onChange={onToggle} />
      <span aria-hidden="true" className={`flex size-6 shrink-0 items-center justify-center rounded-md border-2 peer-focus-visible:outline-2 peer-focus-visible:outline-offset-2 peer-focus-visible:outline-primary ${ticked ? 'border-primary bg-primary text-primary-foreground' : 'border-muted-foreground/60 bg-background'}`}>
        {ticked && <CheckIcon className="size-4" />}
      </span>
    </label> : words}
  </li>;
}

// PastTwinPicks: the same on a version that a newer one replaced; what was not sent stays that way.
export function PastTwinPicks({ token, boxId, reviewId, receipt, byOther }: { token: string; boxId: string; reviewId: string; receipt?: ReportReceipt; byOther: boolean }) {
  const twin = useReviewTwin({ token, boxId, reviewId, enabled: true });
  return <TwinPicks twin={twin} boxId={boxId} receipt={receipt} byOther={byOther} />;
}
