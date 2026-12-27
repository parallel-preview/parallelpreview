// reviewSettled: the person sent a report on a handed-over version (or a draft version), or marked it reviewed.
// The layer over the conversation (components/chat/BoxOverlay.tsx) closes on it and returns to the conversation; the
// box page from home does not listen and stays on the box page.

const listeners = new Set<() => void>();

export function reviewSettled(): void {
  for (const listener of listeners) listener();
}

export function onReviewSettled(listener: () => void): () => void {
  listeners.add(listener);
  return () => listeners.delete(listener);
}
