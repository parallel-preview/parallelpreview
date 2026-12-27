// App errors are written to the console with console.warn: the plugin runs in the same page as the shell, and the shell collects the console and uncaught errors and sends them to the host app's log service,
// under the parallelsandbox app id (alongside the app's other console logs, so the surrounding context is visible). Nothing here touches the network itself.
// warn rather than error: many of these lines are diagnostics ([page-end], [NativeShell]…), and logging them as errors would flood the release monitoring that judges new versions by error counts.
import { PAGE_ID } from './pageId';

const MAX_MESSAGE_LEN = 4000;
// Older plugin versions stored undelivered logs on this device (localStorage, one key per "page.program"); they are only read into the console and cleared, nothing new is written
export const PENDING_LOG_PREFIX = 'psbx.log.';

interface StoredEntry {
  message?: unknown;
  stack?: unknown;
  ts?: unknown;
}

// The stack goes to console.warn inside an Error: the shell records it as this entry's stack (older shells append it to the message)
function write(message: string, stack?: string): void {
  const text = message.slice(0, MAX_MESSAGE_LEN);
  if (!stack) {
    console.warn(text);
    return;
  }
  const carrier = new Error('');
  carrier.stack = stack.slice(0, MAX_MESSAGE_LEN);
  console.warn(text, carrier);
}

// mirror: false means the caller already printed the same line to the console (the shell has it), so it isn't printed again here.
export function reportError(message: string, stack?: string, mirror = true): void {
  if (!mirror) return;
  write(message, stack);
}

function storage(): Storage | null {
  try { return typeof localStorage === 'undefined' ? null : localStorage; } catch { return null; }
}

/** Logs that older plugin versions left on this device for other pages (excluding this page; keys are "page.program"). */
export function pendingLogKeys(): { key: string; pageId: string }[] {
  const store = storage();
  if (!store) return [];
  const found: { key: string; pageId: string }[] = [];
  for (let index = 0; index < store.length; index += 1) {
    const key = store.key(index);
    if (!key?.startsWith(PENDING_LOG_PREFIX)) continue;
    const pageId = key.slice(PENDING_LOG_PREFIX.length).split('.')[0];
    if (pageId && pageId !== PAGE_ID) found.push({ key, pageId });
  }
  return found;
}

/**
 * Writes logs left by pages that are gone to the console and clears them: messages are tagged [late page=… route=… at=<original time>]. Returns how many were written.
 */
export function drainPendingLogs(key: string, pageId: string, route?: string): number {
  const store = storage();
  if (!store) return 0;
  let entries: StoredEntry[] = [];
  try { entries = JSON.parse(store.getItem(key) || '[]'); } catch { entries = []; }
  try { store.removeItem(key); } catch { /* ignore */ }
  if (!Array.isArray(entries)) return 0;
  let written = 0;
  for (const entry of entries) {
    if (!entry || typeof entry.message !== 'string') continue;
    const at = typeof entry.ts === 'number' ? ` at=${new Date(entry.ts).toISOString()}` : '';
    const tag = ` [late page=${pageId}${route ? ` route=${route}` : ''}${at}]`;
    write(`${entry.message.slice(0, MAX_MESSAGE_LEN - tag.length)}${tag}`, typeof entry.stack === 'string' ? entry.stack : undefined);
    written += 1;
  }
  return written;
}
