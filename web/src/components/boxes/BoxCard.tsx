import { useEffect, useState, Fragment } from 'react';
import { useTranslation } from '../../i18n/react';
import { Button } from '../../shell';
import { BoxLiveScreen } from './BoxLiveScreen';
import { BoxStatusDot } from './BoxStatusDot';
import { elapsedSeconds, formatElapsed } from '../../lib/time';
import { agentStateOf, boxTitle, lastActivityAt } from '../../lib/boxStatus';
import { hasScreen, waitingKind } from '../../lib/boxTabs';
import type { BoxSummary } from '../../api/types';
import { agentLabel } from "../../lib/agentName";
import { stageSteps } from '../../lib/designs';

// BoxCard: one box on the home page waiting for you: a handover, or the AI asking someone to take over (lib/boxTabs.ts).
// The whole card opens the box page.
// On the left is the thumbnail: a screenshot of the product at handover, or else the box's screen. The thumbnail column has the
// same width on every card so names and buttons line up; landscape screens shrink proportionally inside it.
// On the right: the name, the goal, the status line (waiting for review / AI is waiting for you, which AI, how long since the
// handover / last action), and while still in design, which step it is at;
// below the text, a small "close" (so it can be closed without opening the box page) and the single main action: "use it" for
// a handover, "take over" for a takeover request.
// The buttons sit to the right of the image, under the text, keeping cards short so more fit on a page.
// Waiting cards get no extra tag beside the name: the status line already says "waiting for review" / "AI is waiting for you",
// and a tag would say the same thing twice.
// What the AI wrote in its last step, how long it has been open, specs and repos are details for the box page.
// Cards float with a shadow only (no border), like cards in a host app's conversations: a foreground-colour shadow, which in
// the dark theme becomes a light halo, so the edge shows on both conversation and list backgrounds.

// A review card inside a conversation (in a host app that embeds these screens) stands for one handover or one takeover
// request, and stays in the conversation after the person deals with it:
// outcome is what became of it. With an outcome the status line shows it instead; a reported one only gets "see my report",
// others get no buttons. The list only shows waiting ones and never passes it.
export type BoxCardOutcome = 'reported' | 'superseded' | 'done' | 'returned' | 'closed';

interface CardProps {
  box: BoxSummary;
  outcome?: BoxCardOutcome;
  onSeeReport?: () => void;
  /** The AI asked someone to take over and nobody has yet: the status reads "AI is waiting for you" */
  aiWaiting?: boolean;
  now: number;
}

interface CardActions {
  token: string;
  busy: boolean;
  onOpen: () => void;
  onUse: () => void;
  onTakeOver: () => void;
  onStop: () => void;
}

// example: an example shown to signed-out visitors (components/boxes/GuestExamples.tsx). Tagged "Example" beside the name; not a real box, with no buttons and nothing to open.
type Props = CardProps & (CardActions | { example: true });

export function BoxCard(props: Props) {
  const { box, outcome, onSeeReport, aiWaiting = false, now } = props;
  const actions = 'example' in props ? null : props;
  const example = !actions;
  const { t } = useTranslation();
  const kind = waitingKind(box);
  const shot = box.review?.shotUrl || '';
  const showScreen = hasScreen(box);
  const [imagePortrait, setImagePortrait] = useState<boolean | null>(null);
  const portrait = imagePortrait ?? box.orientation === 'portrait';
  useEffect(() => setImagePortrait(null), [shot]);

  return (
    <li
      className="relative flex gap-3 rounded-[12px] bg-card p-4 shadow-[0_1px_5px_color-mix(in_srgb,var(--foreground)_17%,transparent)]"
      data-testid="box-item"
      data-box-id={box.id}
      data-waiting={kind || undefined}
      data-layout={portrait ? 'portrait' : 'landscape'}
      data-example={example || undefined}
    >
      {actions && <button type="button" onClick={actions.onOpen} aria-label={`${t('boxesOpen')} ${boxTitle(box, box.id)}`}
        className="absolute inset-0 rounded-[12px] outline-none focus-visible:ring-2 focus-visible:ring-ring" data-testid="box-card-open" />}
      {!outcome && kind === 'review' && shot ? (
        <div
          className={`pointer-events-none w-[28%] max-w-[150px] shrink-0 self-start overflow-hidden rounded-[10px] bg-muted ${portrait ? '' : 'aspect-[8/5]'}`}
          data-testid="box-review-shot"
        >
          {/* Phones are portrait: the whole phone must fit in the frame to recognise the screen; cropped to landscape only the status bar would remain. */}
          <img
            src={shot}
            alt=""
            className="h-full w-full object-contain object-top"
            onLoad={(e) => setImagePortrait(e.currentTarget.naturalHeight > e.currentTarget.naturalWidth)}
          />
        </div>
      ) : actions && showScreen ? (
        <div
          className={`pointer-events-none w-[28%] max-w-[150px] shrink-0 self-start ${portrait ? 'aspect-[390/844]' : 'aspect-[8/5]'}`}
          data-testid="box-live-screen"
        >
          <BoxLiveScreen
            boxId={box.id}
            token={actions.token}
            live={box.status === 'ready' || box.status === 'takeover'}
            scale="thumbnail"
            fps={0.5}
            visibleOnly
            poster={box.posterUrl}
            fit="screen"
            className="h-full w-full rounded-[10px]"
          />
        </div>
      ) : null}
      <div className="pointer-events-none flex min-w-0 flex-1 flex-col gap-1">
        <div className="flex flex-wrap items-center gap-x-2">
          <span className="font-heading text-[15px] font-medium" data-testid="box-name">{boxTitle(box, box.id)}</span>
          {example && <span className="shrink-0 rounded-full border border-border px-2 py-[1px] text-[11px] text-muted-foreground" data-testid="box-example-tag">{t('boxesExampleTag')}</span>}
        </div>
        {box.goal && (
          <div className="line-clamp-2 text-[13px] text-muted-foreground" data-testid="box-goal">
            {box.goal}
          </div>
        )}
        {outcome ? (
          <div className="text-[12px] text-muted-foreground" data-testid="box-outcome" data-outcome={outcome}>{t(`boxOutcome_${outcome}`)}</div>
        ) : (
        <div className="flex flex-wrap items-center gap-x-[6px] text-[12px] text-muted-foreground" data-testid="box-meta">
          <BoxStatusDot status={box.status} agent={agentStateOf(box)} aiWaiting={aiWaiting} waiting={kind} />
          {box.clientName && <span data-testid="box-agent">{`· ${agentLabel(box.clientName)}`}</span>}
          {box.review ? (
            <span data-testid="box-handed-over">
              {`· ${t('boxesHandedOver', { elapsed: formatElapsed(elapsedSeconds(box.review.createdAt, now), t) })}`}
            </span>
          ) : lastActivityAt(box) ? (
            <span data-testid="box-last-activity">
              {`· ${t('boxesLastActivity', { elapsed: formatElapsed(elapsedSeconds(lastActivityAt(box), now), t) })}`}
            </span>
          ) : null}
        </div>
        )}
        {/* Once handed over, "waiting for review" in the status line already says it reached review: no extra line */}
        {!outcome && kind !== 'review' && <StageLine stage={box.stage} />}
        {/* When the thumbnail is taller than the text, the buttons sit at its bottom, using the empty space to its lower right; on wide screens the main button isn't stretched into a long bar */}
        {outcome === 'reported' && onSeeReport && (
          <div className="pointer-events-auto relative mt-auto flex max-w-xs pt-2" data-testid="box-actions">
            <Button variant="outline" size="sm" className="min-w-0 flex-1" onClick={onSeeReport} data-testid="box-see-report">{t('boxSeeMyReport')}</Button>
          </div>
        )}
        {!outcome && actions && (
        <div className="pointer-events-auto relative mt-auto flex max-w-xs items-center gap-2 pt-2" data-testid="box-actions">
          <Button variant="outline" size="sm" className="shrink-0" disabled={actions.busy} onClick={actions.onStop}
            aria-label={`${t('boxesStop')} ${boxTitle(box, box.id)}`} data-testid="box-close">{t('close')}</Button>
          <Button className="min-w-0 flex-1" size="sm" disabled={actions.busy} onClick={kind === 'review' ? actions.onUse : actions.onTakeOver} data-testid="box-primary">
            {t(kind === 'review' ? 'boxesUseAsUser' : 'boxesTakeover')}
          </Button>
        </div>
        )}
      </div>
    </li>
  );
}

// StageLine: a "draft - review" line on the card, marking the step matching the AI's latest submission (a draft or a handover).
// The current step is bold and underlined, past steps grey, future ones fainter. Not shown for boxes without a stage or with a
// handover waiting for review.
const STAGE_TEXT = { past: 'text-muted-foreground', current: 'font-semibold text-foreground underline decoration-primary decoration-2 underline-offset-4', future: 'text-muted-foreground/50' } as const;

function StageLine({ stage }: { stage?: string }) {
  const { t } = useTranslation();
  const steps = stageSteps(stage);
  if (!steps) return null;
  return (
    <div className="flex flex-wrap items-center gap-x-2 text-[12px]" data-testid="box-stage" data-stage={stage}>
      {steps.map((step, index) => (
        <Fragment key={step.stage}>
          {index > 0 && <span className="text-muted-foreground/50" aria-hidden="true">—</span>}
          <span className={STAGE_TEXT[step.state]} aria-current={step.state === 'current' ? 'step' : undefined} data-state={step.state}>{t(`designStage_${step.stage}`)}</span>
        </Fragment>
      ))}
    </div>
  );
}
