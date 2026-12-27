import type { BoxStage, BoxSummary, Design, DesignImage } from '../api/types';

// designs.ts: designs in the sandbox, i.e. drafts.
// The order of work is draft → sandbox (review; the sandbox does not distinguish mockups from the real build).
// The AI sends them up with sandbox_draft. One design (topic) has several versions; the person circles, talks and
// types a report in the app, and the AI draws the next version from it.
// Each design is either not final or final: the person toggles it with one tap on the design page, the AI uses
// sandbox_design_final, and drawing a new version puts it back to not final.
//
// A design belongs to the account and the AI conversation that drew it, not to a box; a box is only an optional
// link, and the design stays when the box stops.
//   Home         Designs that are not final sit alongside the sandboxes waiting for you, in the product tab of the
//                linked box (pages/BoxesPage.tsx). A row of tags "Sandbox / Draft" below shows only the kinds
//                present; tapping one shows only that kind.
//                Final designs are in none of the home tabs; they are reached from the box page's draft cell or a
//                link. Tapping one opens its design page (/design/<dsg_…>).
//                These are all things waiting to be looked at and changed, so there is no read/unread state.
//                The design page's "⋯" can delete a design.
//   Design page  Every version of one design, using the same view as the box page's draft cell
//                (components/boxes/DesignUnitView.tsx); with a linked box there is one more row leading to that box.
//   Inner (box page) When the box has drafts, a row of two cells "Draft / Sandbox" sits under the title bar; the
//                 draft cell holds the drafts linked to this box. Without drafts the row does not appear and the page
//                 is just the sandbox cell (it also does not appear for visitors who came in through a share link).
//   Draft        The draft canvas (@parallelpreview/review/draft-canvas): circle, tap, type or talk right on the image.
//   Card         A box with a stage gets a "Draft — Review" row marking which step it has reached.

// A cell on the box page: draft, or "sandbox" (the box page as it is)
export type BoxUnit = 'draft' | 'sandbox';

// boxUnits: the row under the box page's title bar. The "Draft / Sandbox" cells appear only when the box data's draft
// count is not 0; with no drafts the whole row is absent.
export function boxUnits(box: BoxSummary): BoxUnit[] {
  return box.designs?.draft ? ['draft', 'sandbox'] : [];
}

// initialUnit: which cell the box page opens on. The default is sandbox; only when coming from the box row on a
// design page (URL carries ?unit=draft&topic=) does it open on that design in the draft cell. If this page has no
// draft cell (list not yet updated, or a visitor from a share link) it still falls back to sandbox.
export function initialUnit(search: string, units: BoxUnit[]): { unit: BoxUnit; topic: string } {
  const params = new URLSearchParams(search);
  const unit = params.get('unit') as BoxUnit | null;
  if (unit && unit !== 'sandbox' && units.includes(unit)) return { unit, topic: params.get('topic') || '' };
  return { unit: 'sandbox', topic: '' };
}

// designUnitPath: the linked-box row on a design page goes to that box page, opened on this design in the draft cell.
export function designUnitPath(boxId: string, topic: string): string {
  return `/box/${encodeURIComponent(boxId)}?unit=draft&topic=${encodeURIComponent(topic)}`;
}

const newestFirst = (a: Design, b: Design) => (Date.parse(b.createdAt) - Date.parse(a.createdAt)) || (b.version - a.version);

// readyTags: which tags go in the row under a product tab: sandbox first, then draft, only those present on this
// page. If the page is empty the row does not appear.
export function readyTags(counts: Record<BoxUnit, number>): BoxUnit[] {
  return (['sandbox', 'draft'] as BoxUnit[]).filter((unit) => counts[unit] > 0);
}

export interface DesignTopic { topic: string; latest: Design; count: number }

// designTopics: the designs (topics) in the draft cell, most recently changed first; latest is its newest version.
export function designTopics(designs: Design[]): DesignTopic[] {
  const byTopic = new Map<string, DesignTopic>();
  for (const design of designs) {
    const seen = byTopic.get(design.topic);
    if (!seen) byTopic.set(design.topic, { topic: design.topic, latest: design, count: 1 });
    else {
      seen.count += 1;
      if (design.version > seen.latest.version) seen.latest = design;
    }
  }
  return [...byTopic.values()].sort((a, b) => newestFirst(a.latest, b.latest));
}

// topicVersions: every version of one design, v1 first (the version chips on screen are reversed, newest on the left).
export function topicVersions(designs: Design[], topic: string): Design[] {
  return designs.filter((design) => design.topic === topic).sort((a, b) => a.version - b.version);
}

export const STAGES: BoxStage[] = ['draft', 'review'];
export type StageState = 'past' | 'current' | 'future';

// stageSteps: the state of each step in the card's "Draft — Review" row: done, current, or not reached yet.
// No stage (or an unknown one) returns null: the card has no such row.
export function stageSteps(stage?: string): { stage: BoxStage; state: StageState }[] | null {
  const at = STAGES.indexOf(stage as BoxStage);
  if (at < 0) return null;
  return STAGES.map((value, index) => ({ stage: value, state: index < at ? 'past' : index === at ? 'current' : 'future' }));
}

// stableImages: the list is refetched every 5 seconds and the backend returns different presigned URLs each time;
// swapping them in directly would re-download every image and flash every 5 seconds. The same version (same id, same
// number of images) keeps the previous URLs until maxAgeMs (presigned URLs are valid for at least an hour).
// The caller keeps the cache.
export function stableImages<T extends Design>(next: T[], cache: Map<string, { images: Design['images']; at: number }>, now: number, maxAgeMs = 30 * 60_000): T[] {
  const ids = new Set<string>();
  const result = next.map((design) => {
    ids.add(design.id);
    const kept = cache.get(design.id);
    if (kept && kept.images.length === design.images.length && now - kept.at < maxAgeMs) return { ...design, images: kept.images };
    cache.set(design.id, { images: design.images, at: now });
    return design;
  });
  for (const id of [...cache.keys()]) if (!ids.has(id)) cache.delete(id);
  return result;
}

// designReportLabel: the "what this report is about" label on a report, e.g. draft "Booking flow" v2, with "· 2/3"
// appended when there are several images (image is the zero-based index). t follows i18next's t (tests pass a fake).
export function designReportLabel(t: (key: string, values?: Record<string, unknown>) => string, design: Design, image?: number): string {
  const base = t('designReportSource', { topic: design.topic, version: design.version });
  if (image === undefined || design.images.length <= 1) return base;
  return t('designReportSourceImage', { label: base, n: image + 1, total: design.images.length });
}
