import type { BoxSummary } from '../api/types';
import { sceneUrlOf } from './boxStatus';
import { hasScreen } from './boxTabs';
import type { WakeTarget } from './boxWake';

// Every entry uses the declared review target, including screen reviews that also have a web backend.
export function reviewTarget(box: BoxSummary): { kind: 'screen' } | { kind: 'web'; url: string } | null {
  if (!box.review) return null;
  // A waiting review can outlive its leased phone. Never open an empty box
  // desktop as if it were still the phone the agent handed over.
  if (box.review.screen) return hasScreen(box) ? { kind: 'screen' } : null;
  const url = box.review?.url || sceneUrlOf(box);
  if (!url) return null;
  try {
    const parsed = new URL(url);
    if (!['https:', 'http:'].includes(parsed.protocol)) return null;
    return { kind: 'web', url: parsed.href };
  } catch { return null; }
}

// What opening the box's review waits for (lib/boxWake): a web review opens a page served by the box;
// screen reviews, and a box with no review, show the box's screen.
export function reviewWakeTarget(box: BoxSummary): WakeTarget {
  return reviewTarget(box)?.kind ?? 'screen';
}
