import { useCallback, useEffect, useRef, useState } from 'react';
import { api, ApiError } from '../api/client';
import type { BoxMessage, Design } from '../api/types';
import { stableImages } from './designs';
import { guestId } from './reportSender';

// Refetch at the same pace as the box list, so a new version the AI draws appears on its own without pull-to-refresh.
const DESIGN_REFRESH_MS = 5000;

// usePolledDesigns: reads once when enabled, then every 5 seconds; on failure keeps the last result, and failed lets the screen say so and offer a retry.
// missing means the server says it doesn't exist (404: the design page's design is gone). owner means the viewer is the account that drew it; only the design page's response carries it;
// when absent (the list only ever holds the account's own designs) they are the viewer's own.
function usePolledDesigns<T extends Design>(fetcher: (() => Promise<{ designs: T[]; owner?: boolean }>) | null) {
  const [designs, setDesigns] = useState<T[] | null>(null);
  const [owner, setOwner] = useState(true);
  const [failed, setFailed] = useState(false);
  const [missing, setMissing] = useState(false);
  const cache = useRef(new Map<string, { images: Design['images']; at: number }>());
  const load = useCallback(async () => {
    if (!fetcher) return;
    try {
      const res = await fetcher();
      setDesigns(stableImages(res.designs || [], cache.current, Date.now()));
      setOwner(res.owner !== false);
      setFailed(false); setMissing(false);
    } catch (err) {
      setFailed(true); setMissing(err instanceof ApiError && err.status === 404);
    }
  }, [fetcher]);
  useEffect(() => {
    if (!fetcher) return;
    void load();
    const id = setInterval(() => void load(), DESIGN_REFRESH_MS);
    return () => clearInterval(id);
  }, [fetcher, load]);
  return { designs, owner, failed, missing, reload: load };
}

// useBoxDesigns: for the box page's draft tab: every version linked to this box. Reads only when that tab is selected.
export function useBoxDesigns(token: string, boxId: string, enabled: boolean) {
  const fetcher = useCallback(() => api.boxDesigns(token, boxId), [token, boxId]);
  return usePolledDesigns<Design>(enabled && token ? fetcher : null);
}

// useOpenDesigns: for home: the latest version of each design not yet final. The product tabs' counts need it too, so it keeps reading while home is open.
export function useOpenDesigns(token: string) {
  const fetcher = useCallback(() => api.listOpenDesigns(token), [token]);
  return usePolledDesigns<Design>(token ? fetcher : null);
}

// useDesign: for the design page: every version of this design. Anyone with the link can view, so it also reads when signed out (empty token, public page).
export function useDesign(token: string, designId: string) {
  const fetcher = useCallback(() => api.design(token, designId), [token, designId]);
  return usePolledDesigns<Design>(designId ? fetcher : null);
}

// useDesignMessages: the person's reports on this design (every version), reloaded at the design's pace. The draft tab orders its human turns and delivery
// status by these,
// in the same format as the box tab's box messages. The drawing account reads all of them, other accounts read their own, and signed-out viewers (empty token)
// read those sent from this device by its guest id;
// if they can't be read, there are no reports and the previous ones are kept.
export function useDesignMessages(token: string, designId: string) {
  const [loaded, setLoaded] = useState<{ designId: string; messages: BoxMessage[] }>({ designId: '', messages: [] });
  const load = useCallback(async () => {
    if (!designId) return;
    try {
      const res = await api.designMessages(token, designId, 200, token ? '' : guestId());
      setLoaded({ designId, messages: res.messages || [] });
    } catch { /* no reports to order: the human turns only show what this device just sent */ }
  }, [token, designId]);
  useEffect(() => {
    if (!designId) return;
    void load();
    const id = setInterval(() => void load(), DESIGN_REFRESH_MS);
    return () => clearInterval(id);
  }, [designId, load]);
  // Switched to another design: the previous design's reports must not stay on screen
  return { messages: loaded.designId === designId ? loaded.messages : [], reload: load };
}
