import type { BoxAgentState } from '../api/types';

// statusKey — the status constants are the machine's state (ready only means it is up and accepting commands), unrelated to whether it is doing work.
// A healthy machine (ready) gets no label: the sentence under the list card and the box page's screen already say what it is doing. Only abnormal states or ones needing you are labeled.
// takeover is also the state when the AI asked for a person with sandbox_takeover and nobody has taken it yet: then it reads "AI is waiting for you", not "You are taking over" (aiWaiting).
export function statusKey(status: string, aiWaiting = false): string {
  if (status === 'takeover' && aiWaiting) return 'takeoverAiWaitingNoNote';
  const map: Record<string, string> = {
    spare: 'boxesStatusSpare',
    claimed: 'boxesStatusClaimed',
    takeover: 'boxesStatusTakeover',
    frozen: 'boxesStatusFrozen',
    archived: 'boxesStatusArchived',
    stopping: 'boxesStatusStopping',
    terminated: 'boxesStatusTerminated',
    interrupted: 'boxesStatusInterrupted',
  };
  return map[status] || '';
}

// aiWaitingForYou — the AI asked for a takeover (not one the person started), and nobody has taken it yet (waiting).
export function aiWaitingForYou(boxId: string, takeovers: { boxId: string; byHuman: boolean; status: string }[]): boolean {
  return takeovers.some((t) => t.boxId === boxId && !t.byHuman && t.status === 'waiting');
}

export type BoxLiveState = 'live' | 'frozen' | 'stopped';

// agentStateOf — the AI state the status line should state, or an empty string to fall back to the machine state.
// Freezing is only a cost-saving mechanism for idle boxes and resumes automatically when the AI calls; "Frozen" leaves people guessing what's next, so when the machine is healthy (ready)
// or frozen, say what the AI is doing instead. Starting, you are taking over, and stopped still describe the machine; so does a control that doesn't return agent.
export function agentStateOf(box: { status: string; agent?: { state: BoxAgentState } }): BoxAgentState | '' {
  if (box.status !== 'ready' && box.status !== 'frozen') return '';
  return box.agent?.state || '';
}

// liveState — whether this box is alive, frozen, or already stopped. The list card and the box page's status dot share this check.
// It looks only at the machine state and doesn't guess from how long ago the last event was: a ten-minute build
// writes no events in between, so a guessed "idle" would be wrong. Whether it is idle is told by the "last action" time next to it.
export function liveState(status: string): BoxLiveState {
  // Archived boxes are asleep like frozen ones: opening one wakes it (restoring from a cold snapshot takes a minute or two)
  if (status === 'frozen' || status === 'archived') return 'frozen';
  if (status === 'stopping' || status === 'terminated' || status === 'interrupted') return 'stopped';
  return 'live';
}

// boxTitle — the box name shown to people. An id (rvdkp2m75hu2) means nothing to people, so use the name the agent gave when opening the box first,
// then the projects the box touched, and only then (or when the box isn't in the list) fall back to the id.
// Shared by the sandbox card, the box page's title bar and the takeover list, so the same box has the same name in all three places.
export function boxTitle(box: { name?: string; repos?: string[] } | null | undefined, boxId: string): string {
  if (box?.name) return box.name;
  if (box?.repos && box.repos.length > 0) return box.repos.join(' + ');
  return boxId;
}

// lastActivityAt — when this box last had any activity; empty string if never.
export function lastActivityAt(box: { lastUsedAt?: string; lastEvent?: { at: string } }): string {
  return box.lastEvent?.at || box.lastUsedAt || '';
}

// sceneUrlOf — the URL that opens this box directly as the product, or an empty string if it can't.
// This is what opens when a person goes in as a user, rather than streaming the box's virtual screen:
// the browser renders itself, with native touch, native momentum scrolling and no latency, and ten open at once cost the box no CPU.
// The entry is only offered for services the agent marked as web: a box that declares only an API would open a page of JSON, not a product.
// The decision comes from the agent's declaration rather than system guessing; it knows best what it is running this time.
// Newer boxes have a URL per web-marked service, and control returns webUrl (the first web-marked service) directly, which is opened.
// Older boxes have only a scene URL that leads to the first declared service, so the entry is offered only when that first one is marked web: with web after the API,
// the button would open that API's JSON (the older boxd scene entry is fixed to the first service).
export function sceneUrlOf(box: {
  status: string;
  sceneUrl?: string;
  webUrl?: string;
  services?: { name: string; port: number; web?: boolean }[];
}): string {
  if (liveState(box.status) !== 'live') return '';
  if (box.webUrl) return box.webUrl;
  if (!box.sceneUrl || !box.services?.[0]?.web) return '';
  return box.sceneUrl;
}

// asleep — boxes that must be woken when opened: frozen (thawing takes a second or two) or archived (cold boot from a cold snapshot, a minute or two).
export function asleep(status: string | undefined): boolean {
  return status === 'frozen' || status === 'archived';
}

// stopDeletesForGood — a stopped box is archived for 7 days and comes back when opened; stopping an archived box again deletes it permanently, along with its archived files.
// The list card, the box page's close and home's clear-all share this check, and the confirmation says whether it can be recovered accordingly.
export function stopDeletesForGood(status: string | undefined): boolean {
  return status === 'archived';
}

// stopConfirmKey — the sentence in the confirmation when closing.
export function stopConfirmKey(status: string | undefined): string {
  return stopDeletesForGood(status) ? 'boxesDeleteArchivedConfirm' : 'boxesStopConfirm';
}
