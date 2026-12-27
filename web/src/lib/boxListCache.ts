import { api } from '../api/client';
import type { BoxSummary } from '../api/types';
import { cleanUpDevice } from './deviceCleanup';

// The boxes the list last read: the list page and the box page (including use it) both read the list with loadBoxes, and the result is stored here, for the same account only.
// Opening a box page or "use it" from the list draws from this copy first, instead of waiting for the box page to read the list again before switching (it still rereads every 5 seconds afterwards).
// A newer list read by the box page also updates the list page (subscribeBoxes): after "done reviewing" or sending a report the box page rereads at once, so swiping back to the list already shows the new state
// instead of staying on "Ready for you" until the list's next round. Each page reads every 5 seconds; a read sent earlier than the current copy that returns later doesn't overwrite it,
// so a stale copy can't put a just-reviewed box back to "Ready for you".
// How often the list page, box page and handover link reread boxes
export const BOX_REFRESH_MS = 5000;

let owner = '';
let boxes: BoxSummary[] = [];
let sent = 0, held = 0;
const listeners = new Set<(tenantId: string, list: BoxSummary[]) => void>();

export async function loadBoxes(token: string, tenantId: string): Promise<BoxSummary[]> {
  const read = ++sent;
  const res = await api.listBoxes(token);
  if (read < held) return owner === tenantId ? boxes : res.boxes;
  owner = tenantId;
  boxes = res.boxes;
  held = read;
  listeners.forEach((listener) => listener(owner, boxes));
  void cleanUpDevice(token, tenantId, boxes);
  return boxes;
}

export function subscribeBoxes(tenantId: string, onBoxes: (list: BoxSummary[]) => void): () => void {
  const listener = (who: string, list: BoxSummary[]) => { if (who === tenantId) onBoxes(list); };
  listeners.add(listener);
  return () => { listeners.delete(listener); };
}

export function cachedBox(tenantId: string, id: string): BoxSummary | undefined {
  return tenantId && tenantId === owner ? boxes.find((box) => box.id === id) : undefined;
}
