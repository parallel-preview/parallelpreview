// The id and start time of this page (the app's WebView, or one browser tab): the live record uses it as its key
// (pageSession), as do logs that older plugins stored on this device (clientLog).
// Kept on window: when the plugin is updated (old version unloaded, new one mounted) this file runs again, and the same
// page keeps the same id.
interface PageIdentity { id: string; startedAt: number }

function create(): PageIdentity {
  const random = typeof crypto !== 'undefined' && crypto.randomUUID ? crypto.randomUUID().slice(0, 8) : Math.random().toString(36).slice(2, 10);
  return { id: `${Date.now().toString(36)}-${random}`, startedAt: Date.now() };
}

const holder = (typeof window !== 'undefined' ? window : globalThis) as unknown as { __psbxPage?: PageIdentity };
const identity = holder.__psbxPage ??= create();

export const PAGE_ID = identity.id;
export const PAGE_STARTED_AT = identity.startedAt;
