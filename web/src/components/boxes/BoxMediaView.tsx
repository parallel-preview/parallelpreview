import { useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import { useTranslation } from '../../i18n/react';
import { BoxPageBar } from './BoxPageBar';
import { MediaTile } from './MediaParts';
import { MediaViewer } from './MediaViewer';
import { Button, iconRegistry } from '../../shell';
import { useBoxMedia } from '../../lib/useBoxMedia';
import { flattenMedia, stepKey, type MediaItem } from '../../lib/boxMedia';
import { eventCommand, eventText } from '../../lib/boxEvents';
import { boxTitle } from '../../lib/boxStatus';
import { formatClock, formatDate } from '../../lib/time';
import { intlLocale } from '../../i18n/config';
import { pushLayer } from '../../lib/router';
import type { BoxEvent, BoxSummary } from '../../api/types';

// Older app shells may lack these icon names: draw nothing
const PhotoIcon: (typeof iconRegistry)['photo'] = iconRegistry.photo ?? (() => null);

// BoxMediaView: a box's "Screenshots & recordings": the recordings and screenshots each step left in the last 7 days, oldest
// first (newest at the bottom, like the timeline).
// One row per step: time, what the step did, and its recordings and screenshots side by side; tap one to enlarge it, with
// previous / next going through the whole box.
// Laid over the box page (which stays mounted, so the takeover connection isn't dropped); back, Esc and the phone's back button
// all return to the box page.

interface Props {
  boxId: string;
  box: BoxSummary | null | undefined;
  onClose: () => void;
}

interface Day {
  label: string;
  steps: { step: BoxEvent; key: string; items: MediaItem[] }[];
}

export function BoxMediaView({ boxId, box, onClose }: Props) {
  const { t, i18n } = useTranslation();
  const { steps, state, reload, retry } = useBoxMedia(boxId, true);
  const [viewing, setViewing] = useState<string | null>(null);
  const scroller = useRef<HTMLDivElement>(null);
  const scrolled = useRef(false);
  const locale = intlLocale(i18n.language);

  // Group by day, with the date as a subheading
  const days = useMemo<Day[]>(() => {
    const items = flattenMedia(steps);
    const out: Day[] = [];
    for (const step of steps) {
      const key = stepKey(step);
      const mine = items.filter((item) => item.step === step);
      if (mine.length === 0) continue;
      const label = formatDate(step.at, locale);
      if (out[out.length - 1]?.label !== label) out.push({ label, steps: [] });
      out[out.length - 1].steps.push({ step, key, items: mine });
    }
    return out;
  }, [steps, locale]);

  // On first load, stay at the bottom (the newest step)
  useLayoutEffect(() => {
    const el = scroller.current;
    if (!el || scrolled.current || state !== 'ready') return;
    scrolled.current = true;
    el.scrollTop = el.scrollHeight;
  }, [state]);

  // While viewing a large image, Esc closes that image (it handles it itself); don't close the whole page as well
  useEffect(() => {
    if (viewing) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') onClose();
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, [viewing, onClose]);

  const open = (key: string) => {
    pushLayer();
    setViewing(key);
  };

  return (
    <div
      role="dialog"
      aria-label={t('mediaTitle')}
      className="fixed inset-0 flex flex-col bg-background"
      style={{ zIndex: 'var(--z-overlay)' }}
      data-testid="box-media"
    >
      <BoxPageBar title={t('mediaTitle')} status={`${boxTitle(box, boxId)} · ${t('mediaKept')}`} onBack={onClose} />
      <div ref={scroller} className="min-h-0 flex-1 overflow-y-auto" style={{ paddingBottom: 'var(--app-inset-bottom)' }}>
        <div className="mx-auto flex max-w-3xl flex-col px-4 py-3">
          {state === 'loading' && (
            <div className="py-10 text-center text-[13px] text-muted-foreground">{t('loading')}</div>
          )}
          {state === 'error' && (
            <div className="flex flex-col items-center gap-3 py-10 text-center text-[13px] text-muted-foreground" data-testid="box-media-error">
              <span>{t('mediaLoadFailed')}</span>
              <Button variant="outline" onClick={retry}>{t('retry')}</Button>
            </div>
          )}
          {state === 'ready' && days.length === 0 && (
            <div className="flex flex-col items-center gap-2 py-16 text-center" data-testid="box-media-empty">
              <PhotoIcon className="size-8 text-muted-foreground" aria-hidden />
              <div className="text-[15px] font-medium">{t('mediaEmpty')}</div>
              <div className="max-w-xs text-[13px] text-muted-foreground">{t('mediaEmptyHint')}</div>
            </div>
          )}
          {state === 'ready' && days.map((day) => (
            <section key={day.label} className="flex flex-col">
              <h2 className="sticky top-0 z-10 bg-background py-2 text-[12px] font-medium text-muted-foreground">{day.label}</h2>
              {day.steps.map(({ step, key, items }) => {
                const raw = !!eventCommand(step) && !step.note && step.actor !== 'human';
                return <StepRow key={key} step={step} items={items} raw={raw} onOpen={open} />;
              })}
            </section>
          ))}
        </div>
      </div>
      {viewing && <MediaViewer steps={steps} start={viewing} onClose={() => setViewing(null)} onExpired={() => void reload()} />}
    </div>
  );
}

// StepRow: one step. Landscape images go full width under the description; portrait images go on the left with time and
// description on the right. Treated as landscape until loaded, switching once measured as portrait.
function StepRow({ step, items, raw, onOpen }: { step: BoxEvent; items: MediaItem[]; raw: boolean; onOpen: (key: string) => void }) {
  const { t } = useTranslation();
  const [portrait, setPortrait] = useState(false);
  const onDims = (w: number, h: number) => { if (w && h) setPortrait(h > w); };
  const text = (
    <>
      <span className="shrink-0 font-mono text-[12px] text-muted-foreground">{formatClock(step.at)}</span>
      <span className={`min-w-0 break-words ${raw ? 'break-all font-mono text-[12px]' : 'text-[13px]'} ${step.ok ? 'text-foreground/80' : 'text-destructive'}`}>
        {eventText(step, t)}
      </span>
    </>
  );
  const tiles = items.map((item) => (
    <MediaTile key={item.key} item={item} portrait={portrait} onDims={onDims} onOpen={() => onOpen(item.key)} />
  ));
  return portrait ? (
    <div className="flex gap-3 border-b border-border py-3 last:border-b-0" data-testid="media-step">
      <div className="flex w-[46%] max-w-[220px] shrink-0 flex-col gap-2">{tiles}</div>
      <div className="flex min-w-0 flex-1 flex-col gap-1">{text}</div>
    </div>
  ) : (
    <div className="flex flex-col gap-2 border-b border-border py-3 last:border-b-0" data-testid="media-step">
      <div className="flex items-baseline gap-2">{text}</div>
      {tiles}
    </div>
  );
}
