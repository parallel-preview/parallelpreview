import { useCallback, useEffect, useState } from 'react';
import { api } from '../api/client';
import { useAuthStore } from '../stores/authStore';
import { reviewTokenFor } from './reviewAccess';
import type { BoxEvent } from '../api/types';

// How often to reload while open: new steps come in and expiring URLs get renewed (control signs URLs valid for at least an hour, unchanged when reloaded within that time)
const REFRESH_MS = 15000;

// useBoxMedia: a box's steps with recordings or screenshots from the last 7 days (oldest first). Reads only when active; stops calling the API when closed.
// After one successful read, later failures keep the previous data instead of replacing the page with an error.
export function useBoxMedia(boxId: string, active: boolean) {
  const memberToken = useAuthStore((s) => s.session?.token || '');
  const token = reviewTokenFor(boxId) || memberToken;
  const [steps, setSteps] = useState<BoxEvent[]>([]);
  const [state, setState] = useState<'loading' | 'ready' | 'error'>('loading');

  const reload = useCallback(async () => {
    if (!token) return;
    try {
      const res = await api.boxMedia(token, boxId);
      setSteps(res.steps || []);
      setState('ready');
    } catch {
      setState((prev) => (prev === 'ready' ? prev : 'error'));
    }
  }, [boxId, token]);

  useEffect(() => {
    if (!active) return;
    void reload();
    const id = setInterval(() => void reload(), REFRESH_MS);
    return () => clearInterval(id);
  }, [active, reload]);

  const retry = useCallback(() => {
    setState('loading');
    void reload();
  }, [reload]);

  return { steps, state, reload, retry };
}
