import { useLayoutEffect, useRef, useState, type ReactNode } from 'react';
import { useTranslation } from '../../i18n/react';
import type { TimelineItem } from '../../lib/useBoxTimeline';
import { agentLabel } from '../../lib/agentName';
import { formatClock, formatDuration } from '../../lib/time';
import { mediaKey, stepThumb } from '../../lib/boxMedia';
import { StepThumb } from './MediaParts';

// BoxTimeline: the expanded conversation: the agent's messages, your messages (with images), and actions the platform recorded
// (with the agent's notes), in time order with the newest at the bottom; live is the step currently running, placed last.
// Actions show one line; tapping expands it in place: the note wrapped in full, with the raw command below.
// Actions with recordings or screenshots get a thumbnail under the line; tapping it opens the large image (tapping the text
// still expands).
// Scrolling: when at the bottom, new items scroll into view; when reading older entries, it stays put.

// Within this many px of the bottom counts as at the bottom
const STICK_PX = 48;

interface Props {
  items: TimelineItem[];
  agentName?: string;
  // On wide screens showing only the screen, the column is hidden (not unmounted); when it reappears it returns to where it was,
  // or to the newest if it was at the bottom
  visible: boolean;
  onOpenImage: (url: string) => void;
  // Tapping a thumbnail under an action: passes that file's mediaKey
  onOpenMedia: (key: string) => void;
  live: ReactNode;
}

export function BoxTimeline({ items, agentName, visible, onOpenImage, onOpenMedia, live }: Props) {
  const { t } = useTranslation();
  const scroller = useRef<HTMLDivElement | null>(null);
  const stick = useRef(true);
  const savedTop = useRef(0);
  const [opened, setOpened] = useState<Set<string>>(() => new Set());
  const lastKey = items[items.length - 1]?.key;
  const hasLive = !!live;

  useLayoutEffect(() => {
    const el = scroller.current;
    if (el && visible && stick.current) el.scrollTop = el.scrollHeight;
  }, [lastKey, hasLive, visible]);

  useLayoutEffect(() => {
    const el = scroller.current;
    if (el && visible && !stick.current) el.scrollTop = savedTop.current;
  }, [visible]);

  const onScroll = () => {
    const el = scroller.current;
    if (!el || !visible) return;
    stick.current = el.scrollHeight - el.scrollTop - el.clientHeight < STICK_PX;
    savedTop.current = el.scrollTop;
  };

  const toggle = (key: string) => setOpened((prev) => {
    const next = new Set(prev);
    if (next.has(key)) next.delete(key);
    else next.add(key);
    return next;
  });

  return (
    <div ref={scroller} onScroll={onScroll} className="min-h-0 flex-1 overflow-y-auto">
      {items.length === 0 && !live ? (
        <div className="py-6 text-center text-[13px] text-muted-foreground" data-testid="box-timeline">{t('timelineEmpty')}</div>
      ) : (
        <div className="flex flex-col px-4 py-[7px]" data-testid="box-timeline">
          {items.map((item) => {
            if (item.kind === 'event') {
              const open = opened.has(item.key);
              const took = item.ms != null && item.ms >= 1000 ? formatDuration(item.ms / 1000, t) : '';
              const row = (
                <button
                  key={item.key}
                  type="button"
                  onClick={() => toggle(item.key)}
                  aria-expanded={open}
                  className="flex w-full items-baseline gap-2 py-[5px] text-left touch-input:py-3"
                  title={open ? undefined : item.command || undefined}
                  data-testid="timeline-event"
                >
                  <span className="shrink-0 font-mono text-[12px] text-muted-foreground">{formatClock(item.at)}</span>
                  <span className="min-w-0 flex-1">
                    <span
                      className={`block ${open ? 'whitespace-pre-wrap break-words' : 'truncate'} ${item.raw ? 'font-mono text-[12px]' : 'text-[13px]'} ${item.raw && open ? 'break-all' : ''} ${item.ok ? 'text-foreground/80' : 'text-destructive'}`}
                    >
                      {item.text}
                    </span>
                    {open && item.command && !item.raw && (
                      <span className="mt-[2px] block break-all font-mono text-[12px] text-muted-foreground">{item.command}</span>
                    )}
                  </span>
                  {took && <span className="shrink-0 text-[12px] text-muted-foreground">{took}</span>}
                </button>
              );
              if (!stepThumb(item.media)) return row;
              // The thumbnail lines up with the text above (leaving the time column empty on the left)
              return (
                <div key={item.key} className="flex flex-col">
                  {row}
                  <div className="flex gap-2 pb-[6px]">
                    <span className="w-[5ch] shrink-0 font-mono text-[12px]" aria-hidden />
                    <StepThumb media={item.media} onOpen={(index) => onOpenMedia(mediaKey(item.key, index))} />
                  </div>
                </div>
              );
            }
            return (
              <div
                key={item.key}
                className={`my-[5px] flex max-w-[85%] flex-col gap-[6px] rounded-[14px] px-[11px] py-2 text-[14px] ${
                  item.sender === 'human'
                    ? 'self-end rounded-br-[4px] bg-primary text-primary-foreground'
                    : 'self-start rounded-bl-[4px] bg-muted'
                }`}
                data-testid="timeline-message"
              >
                {item.images.length > 0 && (
                  <div className={`grid gap-[6px] ${item.images.length > 1 ? 'grid-cols-2' : 'grid-cols-1'}`}>
                    {item.images.map((image, i) => (
                      <button
                        key={i}
                        type="button"
                        className="h-[82px] w-[132px] overflow-hidden rounded-[8px] bg-black/10"
                        onClick={() => onOpenImage(image.url)}
                        aria-label={t('composerViewImage')}
                      >
                        <img src={image.url} alt="" className="h-full w-full object-cover" />
                      </button>
                    ))}
                  </div>
                )}
                {item.text && <div className="whitespace-pre-wrap break-words">{item.text}</div>}
                <div className={`text-[11px] ${item.sender === 'human' ? 'text-right text-primary-foreground/75' : 'text-muted-foreground'}`}>
                  {item.sender === 'agent' && agentName ? `${agentLabel(agentName)} · ` : ''}
                  {formatClock(item.at)}
                </div>
              </div>
            );
          })}
          {live}
        </div>
      )}
    </div>
  );
}
