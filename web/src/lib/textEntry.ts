// Focusing one of these brings up a phone's soft keyboard: text-like inputs, textarea, contenteditable (not read-only or disabled).
// Duck-typed so tests run in node without a DOM.
const TEXT_INPUT_TYPES = new Set(['text', 'search', 'email', 'url', 'tel', 'password', 'number', '']);

export type MaybeEntry = { tagName?: string; type?: string; readOnly?: boolean; disabled?: boolean; isContentEditable?: boolean };

export function isTextEntry(el: MaybeEntry | null | undefined): boolean {
  if (!el) return false;
  const tag = (el.tagName ?? '').toUpperCase();
  if (tag === 'TEXTAREA') return !el.readOnly && !el.disabled;
  if (tag === 'INPUT') return TEXT_INPUT_TYPES.has((el.type ?? '').toLowerCase()) && !el.readOnly && !el.disabled;
  return el.isContentEditable === true;
}
