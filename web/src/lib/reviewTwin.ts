import { useEffect, useState } from 'react';
import { updateReportDraft } from '../shell';
import { api } from '../api/client';
import type { ReviewTwin, TwinFinding } from '../api/types';

// reviewTwin.ts: points picked by the review twin go into "Your report". On every handover it uses the version at the
// same time as you; while it is still at it this asks every 5 seconds, adding the points it picked one by one to this
// device's report draft (the same draft as your own circles), with the source "Review twin · step N". Points you
// delete are not added back: which ones were added is remembered on this device (localStorage, per draft).

const POLL_MS = 5_000;
const IMPORTED_MAX = 200;

export function twinNoteId(finding: TwinFinding): string { return `twin-${finding.id}`; }
export function isTwinNote(id: string): boolean { return id.startsWith('twin-'); }

const importedKey = (draftKey: string) => `psbx-twin-imported:${draftKey}`;

function imported(draftKey: string): string[] {
  try {
    const list = JSON.parse(localStorage.getItem(importedKey(draftKey)) || '[]');
    return Array.isArray(list) ? list.filter((id) => typeof id === 'string') : [];
  } catch { return []; }
}

function markImported(draftKey: string, ids: string[]): void {
  try { localStorage.setItem(importedKey(draftKey), JSON.stringify([...new Set([...imported(draftKey), ...ids])].slice(-IMPORTED_MAX))); }
  catch { /* cannot remember: after a refresh they may be added once more, and the person deletes them again */ }
}

// importTwinFindings adds the points not yet added to the draft (fetching the images too, saved on this device like
// "Add to report").
export async function importTwinFindings(draftKey: string, reviewId: string, findings: TwinFinding[], label: (step: number) => string): Promise<number> {
  const done = new Set(imported(draftKey));
  const fresh = findings.filter((finding) => !done.has(finding.id));
  if (!fresh.length) return 0;
  const notes = await Promise.all(fresh.map(async (finding) => {
    const image = finding.imageUrl ? await fetch(finding.imageUrl).then((res) => res.ok ? res.blob() : undefined).catch(() => undefined) : undefined;
    return { id: twinNoteId(finding), text: finding.text, source: { kind: 'attachment' as const, label: label(finding.step) }, ...(image ? { image } : {}) };
  }));
  await updateReportDraft(draftKey, (current) => ({
    ...current, reviewId: current.reviewId || reviewId,
    notes: [...current.notes, ...notes.filter((note) => !current.notes.some((item) => item.id === note.id))],
  }));
  markImported(draftKey, fresh.map((finding) => finding.id));
  return fresh.length;
}

// useReviewTwin: this version's review twin. While it is still using the version, ask every 5 seconds; when done, add
// the points it picked to the draft. With enabled false (testers from a shared link, no handover) it does not ask.
export function useReviewTwin({ token, boxId, reviewId, draftKey, enabled, label }: {
  token: string; boxId: string; reviewId?: string; draftKey: string; enabled: boolean; label: (step: number) => string;
}): ReviewTwin['status'] {
  const [status, setStatus] = useState<ReviewTwin['status']>('none');
  useEffect(() => {
    if (!enabled || !reviewId) { setStatus('none'); return; }
    let cancelled = false;
    let timer = 0;
    const check = async () => {
      try {
        const twin = await api.reviewTwin(token, boxId, reviewId);
        if (cancelled) return;
        setStatus(twin.status);
        if (twin.findings.length) await importTwinFindings(draftKey, reviewId, twin.findings, label);
        if (twin.status === 'testing' && !cancelled) timer = window.setTimeout(() => void check(), POLL_MS);
      } catch {
        if (!cancelled) timer = window.setTimeout(() => void check(), POLL_MS * 2);
      }
    };
    void check();
    return () => { cancelled = true; window.clearTimeout(timer); };
  }, [token, boxId, reviewId, draftKey, enabled]); // eslint-disable-line react-hooks/exhaustive-deps
  return status;
}
