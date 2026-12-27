import { api } from '../api/client';

// clearBoxes.ts — home's "Clear": closes all sandboxes listed in this product tab at once, leaving drafts alone (pages/BoxesPage.tsx asks first).
// Each sandbox is stopped like the card's "Close" (DELETE /v1/boxes/:id): stopped boxes are archived for 7 days and come back when opened;
// stopping an archived box again deletes it permanently (stopDeletesForGood in lib/boxStatus.ts), and the confirmation states how many separately.

// Maximum number closed at once: stopping a box makes control save the browser state and wait for the host to shut down, and throwing dozens at once jams them all
const CLEAR_AT_ONCE = 4;

// clearBoxes — closes these sandboxes, calling onDone after each (progress). Returns the ids of boxes not closed: they stay in the list, and pressing Clear again retries.
export async function clearBoxes(token: string, boxIds: string[], onDone?: () => void): Promise<string[]> {
  const failed: string[] = [];
  let next = 0;
  const worker = async () => {
    while (next < boxIds.length) {
      const id = boxIds[next++];
      try {
        await api.stopBox(token, id);
      } catch {
        failed.push(id);
      }
      onDone?.();
    }
  };
  await Promise.all(Array.from({ length: Math.min(CLEAR_AT_ONCE, boxIds.length) }, worker));
  return failed;
}
