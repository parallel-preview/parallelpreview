// Shared rrweb settings for recording page structure, used by the review toolbar on product pages (review-capture.js)
// and by the host app's own recordings. Both mask only credential-like fields with asterisks, record everything else,
// and record scroll anchors (recordScrollAnchors).

// Password, payment and one-time-code fields appear only as asterisks in the replay (same rule as reviewTelemetry).
export function sensitiveInput(element: HTMLElement): boolean {
  const input = element as HTMLInputElement;
  return input.type === 'password' || /^(?:cc-|one-time-code)/.test(input.autocomplete || '') || /pass|token|secret|card|otp|code/i.test(input.name || '');
}

export const replayInputMasking = {
  maskInputOptions: { password: true },
  maskInputFn: (text: string, element: HTMLElement) => (sensitiveInput(element) ? '*'.repeat(text.length) : text),
};

// Scroll anchors: on each scroll (when it stops, or every 160ms) record, as an rrweb custom event, the element at the middle
// of the scroller (searching up and down if that is a gap) and its distance from the scroller's top edge.
// The replaying machine has different fonts from the recording one (e.g. PingFang on a Mac, Noto Sans CJK in a box), so line
// heights differ slightly; over a long conversation the same scrollTop lands on different content. The player uses the
// anchors to scroll back to the same element.
// In the payload, id is the scroller (document for page scrolling) and anchor is the anchor element, both rrweb node ids;
// offset is in CSS px.
export const SCROLL_ANCHOR_TAG = 'psbx-scroll-anchor';
const SCROLL_ANCHOR_MS = 160;

type ReplayRecorder = { mirror: { getId(node: Node | null | undefined): number }; addCustomEvent(tag: string, payload: unknown): void };
// stop: stops together with rrweb's record. snapshot: call on every rrweb full snapshot (navigation, checkout); it records an
// anchor for each scroller that is already scrolled.
export interface ScrollAnchors { stop: () => void; snapshot: () => void }

// Start together with rrweb's record. Starting is also a full snapshot, so anything already scrolled (e.g. a conversation
// that scrolls to the bottom on open) is recorded once right away.
export function recordScrollAnchors(record: ReplayRecorder, win: Window = window): ScrollAnchors {
  const doc = win.document;
  const timers = new Map<EventTarget, number>();
  // The anchor must move with the scroll: anything pinned to the screen (fixed, sticky headers) does not count
  const moves = (el: Element, scroller: Element) => {
    for (let node: Element | null = el; node && node !== scroller; node = node.parentElement) {
      if (/^(fixed|sticky)$/.test(win.getComputedStyle(node).position)) return false;
    }
    return true;
  };
  const anchor = (target: EventTarget) => {
    timers.delete(target);
    const page = target === doc;
    const scroller = page ? doc.scrollingElement || doc.documentElement : target as Element;
    if (!scroller || !scroller.isConnected) return;
    const box = page ? { left: 0, top: 0, width: win.innerWidth, height: win.innerHeight } : scroller.getBoundingClientRect();
    const probe = (fx: number, dy: number) => doc.elementsFromPoint(
      Math.min(win.innerWidth - 1, Math.max(0, box.left + box.width * fx)), Math.min(win.innerHeight - 1, Math.max(0, box.top + box.height / 2 + dy)),
    ).find((node) => node !== scroller && scroller.contains(node) && !node.closest('[data-review-laser],[data-review-chrome]') && moves(node, scroller));
    // The middle may fall in the gap between two messages (hitting only the scroller): search outward in 24px steps up
    // and down, also trying a quarter of the width
    let el: Element | undefined;
    for (let step = 0; !el && step <= 16; step++) {
      const dy = (step % 2 ? 1 : -1) * Math.ceil(step / 2) * 24;
      el = probe(0.5, dy) || probe(0.25, dy);
    }
    if (!el) return;
    const id = record.mirror.getId(page ? doc : scroller), anchorId = record.mirror.getId(el);
    if (id < 0 || anchorId < 0) return;
    record.addCustomEvent(SCROLL_ANCHOR_TAG, { id, anchor: anchorId, offset: Math.round((el.getBoundingClientRect().top - box.top) * 10) / 10 });
  };
  const onScroll = (event: Event) => {
    const target = event.target || doc;
    if (!timers.has(target)) timers.set(target, win.setTimeout(() => { try { anchor(target); } catch { /* keep recording without the anchor */ } }, SCROLL_ANCHOR_MS));
  };
  // Scrollers already scrolled at a full snapshot: the replay lines up from the snapshot on, without waiting for another scroll
  const anchorScrolled = () => {
    if ((doc.scrollingElement || doc.documentElement).scrollTop > 0) anchor(doc);
    const all = doc.body ? doc.body.getElementsByTagName('*') : [];
    for (let i = 0; i < all.length && i < 40000; i++) if (all[i].scrollTop > 0) anchor(all[i]);
  };
  const snapshot = () => { win.setTimeout(() => { try { anchorScrolled(); } catch { /* keep recording without the anchor */ } }, 0); };
  doc.addEventListener('scroll', onScroll, { capture: true, passive: true });
  snapshot();
  return {
    stop: () => {
      doc.removeEventListener('scroll', onScroll, true);
      timers.forEach((timer) => win.clearTimeout(timer));
      timers.clear();
    },
    snapshot,
  };
}

// Gzip JSON text. Returns undefined when the WebView has no CompressionStream (before iOS 16.4); the caller then sends it
// uncompressed.
export async function gzipText(text: string): Promise<Blob | undefined> {
  if (typeof CompressionStream === 'undefined') return undefined;
  const stream = new Response(text).body!.pipeThrough(new CompressionStream('gzip'));
  return new Blob([await new Response(stream).arrayBuffer()], { type: 'application/gzip' });
}
