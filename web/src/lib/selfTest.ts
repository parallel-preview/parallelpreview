import type { MediaLook } from '../api/types';
import type { TimelineItem } from './useBoxTimeline';

// selfTest.ts: the AI's own test before handover. The AI records a run with sandbox_shot, marking each finished step in the box (psbx-mark);
// control saves the frame at each step as screenshots of that same recording. After stopping, the AI reviews the screenshots and adds the text
// the person reads (record describe): each step's title (note),
// one to three paragraphs of explanation (detail), the spots to look at on the screenshot (looks, green boxes), and how the run was set up (setup).
// The AI section of the box page lists these one step per row (SelfTestView), laid out like the handover long image; the recording itself is not shown.

export interface SelfTestStep {
  title: string;
  text: string[];
  image: string;
  looks: MediaLook[];
  // Screenshot size in pixels (only when control recorded it): reserves space before the image loads
  width?: number;
  height?: number;
  // Position of this image within its media item (opening it starts the enlarged set from this one)
  index: number;
}

export interface SelfTest {
  key: string;
  at: string;
  // What the AI says this run tests; empty string if not written
  title: string;
  // How the run was set up (account, data, screen size, which version); empty string if not written
  setup: string;
  steps: SelfTestStep[];
}

// isSelfTest: the AI-recorded run on the timeline (a sandbox_shot recording, detail record).
export function isSelfTest(item: TimelineItem): item is Extract<TimelineItem, { kind: 'event' }> {
  return item.kind === 'event' && item.eventKind === 'shot' && item.detail === 'record' && item.actor !== 'human';
}

// selfTestOf: turns one recording into its steps, in the order they were marked.
export function selfTestOf(item: Extract<TimelineItem, { kind: 'event' }>): SelfTest {
  const media = item.media || [];
  const steps = media.flatMap((m, index) => m.kind === 'image' && m.url && typeof m.atMs === 'number'
    ? [{ atMs: m.atMs, step: { title: m.note || '', text: m.detail || [], image: m.url, looks: m.looks || [], width: m.width, height: m.height, index } }] : [])
    .sort((a, b) => a.atMs - b.atMs || a.step.index - b.step.index)
    .map((x) => x.step);
  return { key: item.key, at: item.at, title: item.note || '', setup: item.setup || '', steps };
}

// lookStyle: where a green box sits over the screenshot (the screenshot is wrapped in a relative container).
export function lookStyle(look: MediaLook): { left: string; top: string; width: string; height: string } {
  const pct = (v: number) => `${Math.min(100, Math.max(0, v * 100))}%`;
  return { left: pct(look.x), top: pct(look.y), width: pct(look.w), height: pct(look.h) };
}
