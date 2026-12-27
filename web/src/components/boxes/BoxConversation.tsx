import { iconRegistry } from '../../shell';
import { useTranslation } from '../../i18n/react';
import { BoxTimeline } from './BoxTimeline';
import { cpuBusy, currentWork, type CurrentWork } from '../../lib/boxRunning';
import { formatClock, formatDuration } from '../../lib/time';
import type { TimelineItem } from '../../lib/useBoxTimeline';
import type { BoxRunning } from '../../api/types';

const ChevronIcon = iconRegistry['chevron-up'];

// The box page's conversation (the agent's messages, your notes, every step). On wide screens it is always the full timeline;
// on narrow screens it is a single line when collapsed
// and the timeline when expanded, never both. The step currently running (the agent's note for it, how long it has run, CPU)
// is the last row of the timeline;
// the single line shows that, or the latest item when nothing is running. The page places the input box below this component.

type Translate = (key: string, options?: Record<string, unknown>) => string;

function workText(work: CurrentWork, t: Translate) {
  return (
    <>
      <span className={work.note ? '' : 'font-mono text-[12px]'}>{work.note || work.cmd}</span>
      {work.background && <span className="text-muted-foreground"> · {t('stripBackground')}</span>}
    </>
  );
}

function latestText(item: TimelineItem, t: Translate): string {
  if (item.kind === 'event') return item.text;
  if (item.sender === 'agent') return item.text;
  return t('timelineHumanSaid', { text: item.text || t('composerImagesOnly') });
}

export function ConversationLine({ running, latest, onExpand }: { running: BoxRunning | null; latest: TimelineItem | null; onExpand: () => void }) {
  const { t } = useTranslation();
  const work = currentWork(running);
  const busy = cpuBusy(running);
  return (
    <button
      type="button"
      onClick={onExpand}
      aria-expanded={false}
      className="flex min-h-11 w-full shrink-0 border-t border-border bg-card px-4 py-2 text-left text-[13px] [@media(hover:hover)]:hover:bg-muted/60"
      data-testid="box-activity-line"
    >
      <span className="mx-auto flex w-full max-w-[880px] items-center gap-2">
        {work ? (
          <>
            <span className="size-2 shrink-0 animate-pulse rounded-full bg-primary" />
            <span className="min-w-0 flex-1 truncate" title={work.note ? work.cmd : undefined}>{workText(work, t)}</span>
            {work.elapsedSec != null && <span className="shrink-0 text-[11px] text-muted-foreground">{t('stripElapsed', { t: formatDuration(work.elapsedSec, t) })}</span>}
            {busy != null && <span className="hidden shrink-0 text-[11px] text-muted-foreground sm:inline">{t('stripCpu', { pct: busy, cpus: running?.cpus || 0 })}</span>}
          </>
        ) : latest ? (
          <>
            <span className="size-2 shrink-0 rounded-full bg-muted-foreground/40" />
            <span className="min-w-0 flex-1 truncate">{latestText(latest, t)}</span>
            <span className="shrink-0 text-[11px] text-muted-foreground">{formatClock(latest.at)}</span>
          </>
        ) : (
          <span className="min-w-0 flex-1 truncate text-muted-foreground">{t('stripNothing')}</span>
        )}
        <ChevronIcon className="size-5 shrink-0 text-foreground/60" />
      </span>
    </button>
  );
}

// CurrentWorkRow: the last row of the timeline. The left column, as wide as the time column, holds a blinking dot; on the right,
// the first line is the note (wrapping fully) and the second is the running time and CPU.
function CurrentWorkRow({ running }: { running: BoxRunning | null }) {
  const { t } = useTranslation();
  const work = currentWork(running);
  if (!work) return null;
  const busy = cpuBusy(running);
  const meta = [
    work.elapsedSec != null ? t('stripElapsed', { t: formatDuration(work.elapsedSec, t) }) : '',
    busy != null ? t('stripCpu', { pct: busy, cpus: running?.cpus || 0 }) : '',
  ].filter(Boolean).join(' · ');
  return (
    <div className="flex items-start gap-2 py-[5px]" data-testid="timeline-current">
      <span className="flex h-5 w-[5ch] shrink-0 items-center justify-center font-mono text-[12px]">
        <span className="size-2 animate-pulse rounded-full bg-primary" />
      </span>
      <div className="min-w-0 flex-1">
        <div className="break-words text-[13px] leading-5" title={work.note ? work.cmd : undefined}>{workText(work, t)}</div>
        {meta && <div className="text-[11px] text-muted-foreground">{meta}</div>}
      </div>
    </div>
  );
}

interface PanelProps {
  items: TimelineItem[];
  running: BoxRunning | null;
  agentName?: string;
  // On wide screens when "expanded" (screen only) the conversation is hidden but stays mounted; when it reappears the timeline
  // must return to the latest item
  visible: boolean;
  // Narrow screens only: collapse to one line
  onCollapse?: () => void;
  onOpenImage: (url: string) => void;
  onOpenMedia: (key: string) => void;
}

export function ConversationPanel({ items, running, agentName, visible, onCollapse, onOpenImage, onOpenMedia }: PanelProps) {
  const { t } = useTranslation();
  const working = !!currentWork(running);
  return (
    <div className="flex min-h-0 flex-1 flex-col" data-testid="box-conversation-panel">
      {onCollapse ? (
        // Narrow screens: the whole title bar is the collapse button (and when collapsed, the whole line expands), not just the arrow on the right
        <button
          type="button"
          onClick={onCollapse}
          aria-expanded
          title={t('activityCollapse')}
          className="flex h-11 w-full shrink-0 items-center justify-between border-b border-border pl-4 pr-1 text-left [@media(hover:hover)]:hover:bg-muted/60"
          data-testid="box-conversation-collapse"
        >
          <span className="text-[13px] font-medium">{t('conversationTitle')}</span>
          <span className="flex size-11 items-center justify-center text-muted-foreground" aria-hidden>
            <ChevronIcon className="size-4 rotate-180" />
          </span>
        </button>
      ) : (
        <div className="flex h-11 shrink-0 items-center border-b border-border pl-4 pr-1">
          <span className="text-[13px] font-medium">{t('conversationTitle')}</span>
        </div>
      )}
      <BoxTimeline items={items} agentName={agentName} visible={visible} onOpenImage={onOpenImage} onOpenMedia={onOpenMedia} live={working ? <CurrentWorkRow running={running} /> : null} />
    </div>
  );
}
