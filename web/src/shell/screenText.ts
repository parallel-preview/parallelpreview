import type { OcrItem } from './index';

const keepEnd = (text: string, max: number) => (text.length > max ? text.slice(text.length - max) : text);

/**
 * Joins pieces of context (a box's goal and steps, text read off its screen) within maxChars: the longest
 * pieces lose their beginning first, every piece keeps its end, empty ones are left out.
 */
export function joinScreen(sections: (string | null | undefined)[], opts: { maxChars?: number } = {}): string {
  const maxChars = opts.maxChars ?? 1500;
  const parts = sections.map((s) => String(s ?? '').trim()).filter(Boolean);
  const room = maxChars - Math.max(0, parts.length - 1);
  const total = (cap: number) => parts.reduce((sum, part) => sum + Math.min(part.length, cap), 0);
  let cap = Math.max(0, ...parts.map((part) => part.length));
  if (total(cap) > room) {
    let low = 0;
    while (low < cap) {
      const mid = Math.ceil((low + cap) / 2);
      if (total(mid) <= room) low = mid;
      else cap = mid - 1;
    }
  }
  return parts.map((part) => keepEnd(part, cap)).filter(Boolean).join('\n');
}

/** Text read off a screen, top to bottom, items on the same line joined by a space; keeps the last maxChars. */
export function ocrText(items: OcrItem[] | null | undefined, opts: { maxChars?: number } = {}): string {
  const sorted = [...(items || [])].sort((a, b) => a.y - b.y || a.x - b.x);
  const rows: { y: number; h: number; parts: string[] }[] = [];
  for (const item of sorted) {
    const text = String(item.text).trim();
    const row = rows[rows.length - 1];
    if (row && Math.abs(item.y - row.y) < Math.min(item.h || 0, row.h || 0) / 2) row.parts.push(text);
    else rows.push({ y: item.y, h: item.h, parts: [text] });
  }
  return keepEnd(rows.map((row) => row.parts.join(' ')).join('\n'), opts.maxChars ?? 1500);
}
