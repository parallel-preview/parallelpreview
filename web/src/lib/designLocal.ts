import { useState } from 'react';
import { useTranslation } from '../i18n/react';
import { create } from 'zustand';
import { api } from '../api/client';
import type { Design } from '../api/types';

// designLocal: designs marked final or deleted show up on this device immediately, without waiting 5 seconds for
// the list to reload. The real state lives in control (designs.final_version; deleted designs are gone); this only
// overlays the list as read, and the next read gives the same result.
//   Final    the button on the design page; it takes effect on press (reverted with a message if it cannot be sent).
//   Delete   "⋯" delete on the design page and on the home list row (useDesignDelete); removed from the list only
//            on success.

interface DesignLocalState {
  // designId → the final state just changed on this device and the latest version shown at the time
  final: Record<string, { final: boolean; version: number }>;
  // deleted designIds
  deleted: Record<string, true>;
}

export const useDesignLocal = create<DesignLocalState>(() => ({ final: {}, deleted: {} }));

// isDesignFinal: whether this design is final. If this device just changed it, use this device's value; if the AI
// has drawn a new version since (the version changed), use the server's, and a new version is not final.
export function isDesignFinal(design: Design, final: DesignLocalState['final']): boolean {
  const mine = final[design.designId];
  return mine && mine.version === design.version ? mine.final : !!design.final;
}

// setDesignFinal: mark or unmark final; `design` is the latest version on screen. If it cannot be sent, revert and
// throw so the screen can say so.
export async function setDesignFinal(token: string, design: Design, final: boolean): Promise<void> {
  const { designId, version } = design;
  const forget = () => useDesignLocal.setState((state) => {
    const next = { ...state.final };
    delete next[designId];
    return { final: next };
  });
  useDesignLocal.setState((state) => ({ final: { ...state.final, [designId]: { final, version } } }));
  try {
    await api.setDesignFinal(token, designId, final, version);
  } catch (err) {
    forget();
    throw err;
  }
}

export async function deleteDesign(token: string, designId: string): Promise<void> {
  await api.deleteDesign(token, designId);
  useDesignLocal.setState((state) => ({ deleted: { ...state.deleted, [designId]: true } }));
}

// useDesignDelete: "Delete this design" in the "⋯" menu. Asks first, then deletes every version; the list drops it
// right away. remove returns whether it was deleted; if it fails, failed is true, the screen says so and the design
// stays.
export function useDesignDelete(token: string) {
  const { t } = useTranslation();
  const [deleting, setDeleting] = useState(false);
  const [failed, setFailed] = useState(false);
  const remove = async (designId: string, topic: string): Promise<boolean> => {
    if (deleting || !window.confirm(t('designDeleteConfirm', { topic }))) return false;
    setDeleting(true); setFailed(false);
    try {
      await deleteDesign(token, designId);
      return true;
    } catch {
      setFailed(true);
      return false;
    } finally { setDeleting(false); }
  };
  return { deleting, failed, remove };
}
