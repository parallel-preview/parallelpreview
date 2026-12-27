import { useEffect, useLayoutEffect, useSyncExternalStore } from 'react';
import { hasTouch } from './platform';

export const WIDE_LAYOUT_MIN_WIDTH = 768;

function readCompact(): boolean {
  if (typeof window === 'undefined') return false;
  return window.innerWidth < WIDE_LAYOUT_MIN_WIDTH;
}

function subscribe(listener: () => void): () => void {
  window.addEventListener('resize', listener);
  return () => window.removeEventListener('resize', listener);
}

export function useIsCompactLayout(): boolean {
  return useSyncExternalStore(subscribe, readCompact, () => false);
}

export function useRootLayoutClasses(): boolean {
  const compact = useIsCompactLayout();
  useLayoutEffect(() => {
    const root = document.documentElement;
    root.classList.toggle('compact-layout', compact);
    root.classList.toggle('wide-layout', !compact);
    root.classList.toggle('touch-input', hasTouch);
    return () => {
      root.classList.remove('compact-layout', 'wide-layout', 'touch-input');
    };
  }, [compact]);
  return compact;
}

export type ThemeMode = 'light' | 'dark' | 'system';

const THEME_KEY = 'psbx.themeMode';

export function readThemeMode(): ThemeMode {
  try {
    const saved = localStorage.getItem(THEME_KEY);
    if (saved === 'light' || saved === 'dark') return saved;
  } catch {
    // localStorage unavailable (private mode) → follow the system
  }
  return 'system';
}

export function applyThemeMode(mode: ThemeMode): void {
  const dark = mode === 'dark' || (mode === 'system' && window.matchMedia('(prefers-color-scheme: dark)').matches);
  const root = document.documentElement;
  root.classList.toggle('theme-dark', dark);
  root.classList.toggle('theme-light', !dark);
  try {
    if (mode === 'system') localStorage.removeItem(THEME_KEY);
    else localStorage.setItem(THEME_KEY, mode);
  } catch {
    // ignore
  }
}

export function useSystemThemeFollow(): void {
  useEffect(() => {
    const media = window.matchMedia('(prefers-color-scheme: dark)');
    const handler = () => {
      if (readThemeMode() === 'system') applyThemeMode('system');
    };
    media.addEventListener('change', handler);
    return () => media.removeEventListener('change', handler);
  }, []);
}
