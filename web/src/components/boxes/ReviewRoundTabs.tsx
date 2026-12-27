import { useCallback, useLayoutEffect, useRef, useState, type RefObject } from 'react';
import { useTranslation } from '../../i18n/react';
import { TabsList, TabsTrigger } from '../../shell';
import { LoadingSpinner } from '../common/LoadingSpinner';
import type { ReviewRound } from '../../lib/reviewRounds';

type RoundTab = Pick<ReviewRound, 'id' | 'kind' | 'number' | 'working' | 'badge'>;

// The horizontally scrolling wrapper around TabsList: overflow measurement and arrow scrolling both act on it.
const listScroller = (bar: HTMLElement | null) => bar?.querySelector<HTMLElement>('[data-slot="tabs-list-scroller"]') ?? null;

// Must be inside <Tabs>: the selected round is controlled by the outer Tabs' value / onValueChange, and TabsList scrolls the selected tab into view itself.
export function ReviewRoundTabs({ rounds, activeId, simpleLabels, barRef }: {
  rounds: RoundTab[]; activeId: string; simpleLabels: boolean;
  barRef?: RefObject<HTMLDivElement | null>;
}) {
  const { t } = useTranslation();
  const localBar = useRef<HTMLDivElement>(null);
  const bar = barRef || localBar;
  const [edges, setEdges] = useState({ overflow: false, left: false, right: false });
  const roundIds = rounds.map((round) => round.id).join('|');
  const measure = useCallback(() => {
    const container = bar.current, scroller = listScroller(container);
    if (!scroller || !container) return;
    // Judge overflow against the whole bar, before reserving arrow space.
    const overflow = scroller.scrollWidth > container.clientWidth + 1;
    const end = Math.max(0, scroller.scrollWidth - scroller.clientWidth);
    const left = Math.min(end, Math.max(0, scroller.scrollLeft));
    const next = { overflow, left: overflow && left > 1, right: overflow && end - left > 1 };
    setEdges((current) => current.overflow === next.overflow && current.left === next.left && current.right === next.right ? current : next);
  }, []);

  useLayoutEffect(() => {
    const container = bar.current, scroller = listScroller(container);
    if (!scroller || !container) return;
    measure();
    scroller.addEventListener('scroll', measure, { passive: true });
    const observer = new ResizeObserver(measure);
    observer.observe(container); observer.observe(scroller);
    scroller.querySelectorAll('[data-slot="tabs-trigger"]').forEach((tab) => observer.observe(tab));
    return () => { scroller.removeEventListener('scroll', measure); observer.disconnect(); };
  }, [measure, roundIds]);

  // Re-measure after the selection or the rounds change, so the arrows update
  useLayoutEffect(() => { measure(); }, [activeId, roundIds, edges.overflow, measure]);

  return <div ref={bar} className="sticky top-0 z-20 -mx-4 flex min-h-12 items-center bg-background sm:-mx-6" data-testid="review-tabs">
    {edges.overflow && <button type="button" className={`size-11 shrink-0 text-xl ${edges.left ? '' : 'invisible'}`} aria-hidden={!edges.left} disabled={!edges.left} tabIndex={edges.left ? 0 : -1}
      aria-label={t('reviewNewerRounds')} onClick={() => listScroller(bar.current)?.scrollBy({ left: -260, behavior: 'smooth' })}>‹</button>}
    <TabsList aria-label={t('reviewSections')} className="px-4 sm:px-6">
      {rounds.map((round) => <TabsTrigger key={round.id} value={round.id}>
        {simpleLabels && round.number === 1 ? t(round.kind === 'ai' ? 'reviewSteps' : 'reviewHuman') : `${t(round.kind === 'ai' ? 'reviewRoundAI' : 'reviewRoundHuman')}${round.number === 1 ? '' : round.number}`}
        {!!round.badge && <span className="flex h-5 min-w-5 items-center justify-center rounded-full bg-foreground px-1.5 text-xs font-semibold tabular-nums text-background" aria-label={t('twinPicked', { count: round.badge })} data-testid="round-badge">{round.badge}</span>}
        {round.working && <LoadingSpinner role="status" aria-label={t('reviewAIWorking')} className="size-3.5" data-testid="round-loader" />}
      </TabsTrigger>)}
    </TabsList>
    {edges.overflow && <button type="button" className={`size-11 shrink-0 text-xl ${edges.right ? '' : 'invisible'}`} aria-hidden={!edges.right} disabled={!edges.right} tabIndex={edges.right ? 0 : -1}
      aria-label={t('reviewOlderRounds')} onClick={() => listScroller(bar.current)?.scrollBy({ left: 260, behavior: 'smooth' })}>›</button>}
  </div>;
}
