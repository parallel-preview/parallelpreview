import type { BoxSummary, Design } from '../api/types';
import { liveState } from './boxStatus';

// boxTabs.ts — what home lists and how it is tabbed (pages/BoxesPage.tsx). The product's whole stance is here:
// a row of sandboxes isn't "a row of machines for you to supervise", it is a row of finished things waiting for you to review as a user.
//
//   Ready for you   the agent handed over (sandbox_review) for you to use the product, or the agent is stuck (sandbox_takeover) and needs you to operate its screen (waitingBoxes),
//                   plus drafts not yet final; both kinds share one list, newest on top (readyEntries). Which boxes are waiting for you, and since when, comes from control's
//                   box.waiting (the same check as MCP's sandbox_waiting); drafts come from control's GET /v1/designs?status=open.
//   Product tabs    the first level is grouped by product (productTabs): a box by its project (the product line the AI gives when opening the box),
//                   a draft by the project of its linked box (control returns it in Design.project). Boxes without a project and drafts without a linked box go on the last tab, "Uncategorized".
//                   Tabs are sorted by name, so new handovers don't move them; the number on a tab is how many items of that product are waiting for you.
//                   The last selected tab is remembered on this device (readProductChoice); when it becomes empty, the first tab is shown.
//
// "Frozen" isn't a state for people, only a cost-saving mechanism for idle boxes that resumes automatically when the AI calls; what people need to know is whether the AI is still there and whose turn it is.

// waitingKind returns what this box is waiting for you to do (control's box.waiting), or an empty string if it isn't waiting for you.
//   review   the agent handed over; go use the product as a user (web opens the product URL; phone and desktop apps open the box's screen, while the agent keeps doing its work)
//   takeover the agent is stuck; go operate its screen (while you have it, the agent waits for you to hand back)
export type WaitingKind = 'review' | 'takeover' | '';

export function waitingKind(box: BoxSummary): WaitingKind {
  return box.waiting?.kind || '';
}

// hasScreen returns whether this box has a screen to show now (whether the card shows a screen frame, and the box page a screen area and takeover).
// A frozen box has no stream, but if something was on screen when it froze, control keeps that frame (posterUrl), so it still counts as having a screen; a phone frozen with the box reconnects on wake,
// and control records such frozen boxes as having something on screen (screenInUse), so they count as having a screen even without a cover, and the handover's phone isn't treated as offline.
// A stopped box has nothing.
export function hasScreen(box: BoxSummary): boolean {
  const state = liveState(box.status);
  if (state === 'stopped') return false;
  if (state === 'frozen') return Boolean(box.posterUrl || box.screenInUse);
  return Boolean(box.screenInUse);
}

// waitingBoxes returns the sandboxes waiting for you: those handed over, and those where the agent asked for a takeover.
export function waitingBoxes(boxes: BoxSummary[]): BoxSummary[] {
  return boxes.filter((b) => !!waitingKind(b));
}

export type ReadyEntry = { type: 'box'; box: BoxSummary; at: number } | { type: 'design'; design: Design; at: number };

const stamp = (at: string) => {
  const parsed = Date.parse(at);
  return Number.isNaN(parsed) ? 0 : parsed;
};

// readyEntries — the whole "Ready for you" list: waiting sandboxes and designs not yet final together, newest on top.
// Sandboxes use waiting.at (when handed over or takeover was requested), designs the time of their latest version.
export function readyEntries(boxes: BoxSummary[], designs: Design[]): ReadyEntry[] {
  const entries: ReadyEntry[] = [
    ...boxes.map((box) => ({ type: 'box' as const, box, at: stamp(box.waiting?.at || '') })),
    ...designs.map((design) => ({ type: 'design' as const, design, at: stamp(design.createdAt) })),
  ];
  return entries.sort((a, b) => b.at - a.at);
}

// entryProject — which product an item belongs to: a sandbox by the box's project, a draft by its linked box's project; empty string means "Uncategorized".
export const entryProject = (entry: ReadyEntry): string => (entry.type === 'box' ? entry.box.project : entry.design.project) || '';

export interface ProductTab {
  // Empty string means "Uncategorized"
  project: string;
  count: number;
}

const byName = (a: string, b: string) => a.localeCompare(b, 'en', { sensitivity: 'base', numeric: true });

// productTabs — the first-level product tabs: only products with something waiting for you get a tab, sorted by name (case-insensitive), "Uncategorized" last.
export function productTabs(entries: ReadyEntry[]): ProductTab[] {
  const counts = new Map<string, number>();
  for (const entry of entries) {
    const project = entryProject(entry);
    counts.set(project, (counts.get(project) ?? 0) + 1);
  }
  return [...counts].map(([project, count]) => ({ project, count }))
    .sort((a, b) => (a.project && b.project ? byName(a.project, b.project) : a.project ? -1 : b.project ? 1 : 0));
}

// shownProduct — which tab to show now: the selected one if it still has items, otherwise the first; null when there is nothing.
export function shownProduct(tabs: ProductTab[], choice: string | null): string | null {
  if (choice !== null && tabs.some((tab) => tab.project === choice)) return choice;
  return tabs[0]?.project ?? null;
}

// The selected tab is remembered on this device, one per account. If it can't be read or written (private mode, blocked), treat it as never selected: show the first tab.
const productChoiceKey = (tenantId: string) => `psbx.homeProduct:${tenantId}`;

export function readProductChoice(tenantId: string): string | null {
  try {
    return localStorage.getItem(productChoiceKey(tenantId));
  } catch {
    return null;
  }
}

export function saveProductChoice(tenantId: string, project: string): void {
  try {
    localStorage.setItem(productChoiceKey(tenantId), project);
  } catch {
    // Open on the first tab next time
  }
}
