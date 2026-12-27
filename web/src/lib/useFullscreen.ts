import { useCallback, useEffect, useState, type RefObject } from 'react';
import { hasTouch, isCapacitor, isElectron } from './platform';

// useScreenFullscreen: makes the box screen area fullscreen (not the whole page). Desktop browsers that support element fullscreen use the browser's (native);
// touch devices, the app shell and Electron always cover the whole window with that area instead of browser fullscreen:
// iOS element fullscreen shows a "<URL> is in full screen" system banner at the top, and that URL carries the takeover token. Both can be left with Esc or a button.
export function useScreenFullscreen(ref: RefObject<HTMLElement | null>) {
  const native = !isElectron && !isCapacitor && !hasTouch && typeof document !== 'undefined' && document.fullscreenEnabled === true;
  const [active, setActive] = useState(false);

  useEffect(() => {
    if (!native) return;
    const handler = () => setActive(!!ref.current && document.fullscreenElement === ref.current);
    document.addEventListener('fullscreenchange', handler);
    return () => document.removeEventListener('fullscreenchange', handler);
  }, [ref, native]);

  useEffect(() => {
    if (native || !active) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') setActive(false);
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, [native, active]);

  const toggle = useCallback(() => {
    if (!native) {
      setActive((v) => !v);
      return;
    }
    if (document.fullscreenElement) void document.exitFullscreen();
    else void ref.current?.requestFullscreen();
  }, [native, ref]);

  const enter = useCallback(() => {
    if (!native) {
      setActive(true);
      return;
    }
    if (!document.fullscreenElement) void ref.current?.requestFullscreen();
  }, [native, ref]);

  return { active, native, toggle, enter };
}

export type ScreenFullscreen = ReturnType<typeof useScreenFullscreen>;
