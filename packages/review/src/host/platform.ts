import { reviewHost } from './index';

// What the review needs from the app shell around it: native app lifecycle, reload guards,
// floating buttons and the app's own DOM replay.

/** Scope for a reload guard that holds off every plugin's update, not only one. */
export const ALL_PLUGINS = '*';

export function isNativeApp(): boolean {
  return reviewHost().platform.isNativeApp;
}

export function onAppStateChange(listener: (active: boolean) => void): Promise<() => void> {
  const subscribe = reviewHost().platform.onAppStateChange;
  return subscribe ? subscribe(listener) : Promise.resolve(() => {});
}

export function registerReloadGuard(guard: () => string | null, scope?: string): () => void {
  return reviewHost().platform.registerReloadGuard(guard, scope);
}

export function suppressFloatingButtons(): () => void {
  return reviewHost().platform.suppressFloatingButtons();
}

export function subscribeReplay(listener: (event: unknown) => void): Promise<() => void> {
  const subscribe = reviewHost().platform.subscribeReplay;
  return subscribe ? subscribe(listener) : Promise.resolve(() => {});
}
