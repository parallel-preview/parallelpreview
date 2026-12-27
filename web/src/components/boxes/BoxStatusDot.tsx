import { useTranslation } from '../../i18n/react';
import { liveState, statusKey, type BoxLiveState } from '../../lib/boxStatus';
import type { WaitingKind } from '../../lib/boxTabs';
import type { BoxAgentState } from '../../api/types';

// BoxStatusDot: a dot plus a word: whether the box is live, frozen or stopped.
// Given agent (agentStateOf), it describes the AI instead: green while the AI is using it; grey when it's busy elsewhere and
// nothing is needed from you;
// yellow when it stopped and you need to decide whether to continue or close. data-state is still the machine state.
// Given waiting (waitingKind), it only says what is waiting for you: the AI stopping after a handover is normal, not a problem,
// so it says nothing about the AI, and the dot and text use the primary colour (the same as "use it").
const COLOR: Record<BoxLiveState, string> = {
  live: 'bg-success',
  frozen: 'bg-warning',
  stopped: 'bg-muted-foreground',
};

const AGENT_COLOR: Record<BoxAgentState, string> = {
  working: 'bg-success',
  away: 'bg-muted-foreground',
  left: 'bg-warning',
  idle: 'bg-warning',
};

const WAITING_KEY: Record<Exclude<WaitingKind, ''>, string> = {
  review: 'boxesWaitingReview',
  takeover: 'boxesWaitingTakeover',
};

export function BoxStatusDot({ status, agent = '', aiWaiting = false, waiting = '' }: { status: string; agent?: BoxAgentState | ''; aiWaiting?: boolean; waiting?: WaitingKind }) {
  const { t } = useTranslation();
  const state = liveState(status);
  const key = waiting ? WAITING_KEY[waiting] : agent ? `boxesAgent_${agent}` : statusKey(status, aiWaiting) || 'boxesLive';
  const color = waiting ? 'bg-primary' : agent ? AGENT_COLOR[agent] : COLOR[state];
  return (
    <span className="inline-flex items-center gap-[5px]" data-testid="box-status-dot" data-state={state} data-agent={agent || undefined} data-waiting={waiting || undefined}>
      <span className={`size-[7px] shrink-0 rounded-full ${color}`} />
      {waiting ? <span className="text-primary-text">{t(key)}</span> : t(key)}
    </span>
  );
}
