import { useEffect, useSyncExternalStore } from 'react';
import { api } from '../api/client';
import type { BoxSummary } from '../api/types';
import { updateMemberSession } from '../stores/authStore';
import { BOX_REFRESH_MS, loadBoxes } from './boxListCache';
import { onReviewSettled } from './reviewSettled';

// chatBoxes — the review cards in a conversation (components/chat/SandboxChatCard.tsx) share one box list, read with the same loadBoxes as the list page;
// while any card is mounted it rereads at the list page's interval, and right after a report is sent or "done reviewing" is pressed it reads again, so the card immediately shows that item's new state.
// A conversation isn't inside ParallelPreview's home page, so the signed-in person and account are connected here on the first read (the same thing SandboxWorkspace does on home).

let boxes: BoxSummary[] | null = null;
let tenantId = '';
let mounted = 0;
let timer: ReturnType<typeof setTimeout> | null = null;
const listeners = new Set<() => void>();

function emit() {
  for (const listener of listeners) listener();
}

async function refresh(): Promise<void> {
  if (timer) clearTimeout(timer);
  timer = null;
  const token = localStorage.getItem('accessToken');
  try {
    if (token) {
      updateMemberSession();
      if (!tenantId) {
        const { tenant } = await api.me(token);
        tenantId = tenant.id;
        updateMemberSession({ tenantId: tenant.id, login: tenant.github_login });
      }
      boxes = await loadBoxes(token, tenantId);
      emit();
    }
  } catch {
    // Can't read (offline, box service busy): cards keep the last state read, and the next round reads again
  }
  if (mounted > 0) timer = setTimeout(() => void refresh(), BOX_REFRESH_MS);
}

onReviewSettled(() => void refresh());

function subscribe(listener: () => void): () => void {
  listeners.add(listener);
  return () => listeners.delete(listener);
}

/** This box's current state: undefined until read, null if it isn't in the list (stopped long ago, or not this account's) */
export function useChatBox(boxId: string): BoxSummary | null | undefined {
  useEffect(() => {
    mounted++;
    if (mounted === 1 || boxes === null) void refresh();
    return () => {
      mounted--;
      if (mounted === 0 && timer) { clearTimeout(timer); timer = null; }
    };
  }, []);
  const list = useSyncExternalStore(subscribe, () => boxes, () => null);
  if (!list) return undefined;
  return list.find((box) => box.id === boxId) ?? null;
}

/** Reread right after a card action such as stop */
export const refreshChatBoxes = (): Promise<void> => refresh();
