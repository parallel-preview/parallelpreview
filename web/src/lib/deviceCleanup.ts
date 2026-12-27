import { pruneReportDrafts } from '../shell';
import { api } from '../api/client';
import type { BoxSummary } from '../api/types';
import { reportError } from './clientLog';
import { pruneNativeReviewData } from './nativeReview';
import { clearRecordingPreviews } from './recordingVideoSource';

// deviceCleanup.ts: things left on this device after a box is closed, cleared when the box list is read
// (called by loadBoxes in boxListCache):
// - the native shell's product page data (one WebKit data store per box on iOS, the box domain's site data on
//   Android): only boxes on the list are kept, and the native shell also keeps those opened within the last hour
// - report drafts (recordings, screenshots): only boxes on the list and boxes stopped within the last seven days are
//   kept (control also keeps a stopped box's screenshots and recordings for 7 days)
// - recording preview temp files (recordingVideoSource)
// The list is read every 5 seconds: this runs once per account when the app starts, then at most every 6 hours.

const BOX_ID = /^[a-z0-9]{12}$/;
const INTERVAL_MS = 6 * 3600_000;
const STOPPED_KEEP_MS = 7 * 24 * 3600_000;
const lastRun = new Map<string, number>();

const live = (box: BoxSummary) => box.status !== 'terminated' && box.status !== 'interrupted';

// endedAt: when the box stopped: endedAt (newer control) → terminatedAt → last used → created.
const endedAt = (box: BoxSummary): string => box.endedAt || box.terminatedAt || box.lastUsedAt || box.createdAt;

export function cleanUpDevice(token: string, tenantId: string, boxes: BoxSummary[], now = Date.now()): Promise<void> | undefined {
  const last = lastRun.get(tenantId);
  if (!token || !tenantId || (last !== undefined && now - last < INTERVAL_MS)) return undefined;
  lastRun.set(tenantId, now);
  return run(token, tenantId, boxes.filter(live).map((box) => box.id), now)
    .catch((error) => reportError(`[device-cleanup] ${error instanceof Error ? `${error.name} ${error.message}` : String(error)}`));
}

async function run(token: string, tenantId: string, liveIds: string[], now: number): Promise<void> {
  void clearRecordingPreviews();
  const stores = await pruneNativeReviewData(liveIds);
  const drafts = await pruneDrafts(token, tenantId, liveIds, now);
  if (stores || drafts) console.info(`[device-cleanup] removed stores=${stores ?? '-'} drafts=${drafts ?? '-'}`);
}

// Draft keys are "account:box id" (reportDraftKey); designs (dsg_…) and the host app's own drafts do not look like a
// box id and are left alone.
async function pruneDrafts(token: string, tenantId: string, liveIds: string[], now: number): Promise<number | null> {
  // Older shell SDKs do not have it
  if (typeof pruneReportDrafts !== 'function') return null;
  const all = (await api.listAllBoxes(token)).boxes || [];
  const keep = new Set([...liveIds, ...all.filter((box) => live(box) || now - Date.parse(endedAt(box)) < STOPPED_KEEP_MS).map((box) => box.id)]);
  const prefix = `${tenantId}:`;
  return pruneReportDrafts((key) => {
    if (!key.startsWith(prefix)) return false;
    const boxId = key.slice(prefix.length);
    return BOX_ID.test(boxId) && !keep.has(boxId);
  });
}
