// Media and screen: video preview, native share, rotating to landscape for images.
import { getAppInfo } from '../shell';
import { loadNative, registerPlugin } from './native';

/** Appends #t=0.001 to a video URL so the first frame shows before playback */
export function videoPreviewUrl(url: string): string {
  return `${url.split('#')[0]}#t=0.001`;
}

const inShell = (): boolean => getAppInfo().runtime === 'capacitor';

/**
 * Native share (link / text): the mobile shell uses the native share sheet (Android WebView has no Web Share API), mobile browsers use navigator.share;
 * desktops have neither, so canNativeShare is false and the caller shows "Copy link". Cancelling rejects; the caller catches it.
 */
export const canNativeShare: boolean = inShell() || (typeof navigator !== 'undefined' && typeof navigator.share === 'function');

export async function shareNative(opts: { title?: string; text?: string; url?: string }): Promise<void> {
  if (inShell()) {
    const { Share } = await loadNative();
    await Share.share(opts);
    return;
  }
  await navigator.share(opts);
}

interface OrientationLockPlugin {
  unlock(): Promise<void>;
  lock(): Promise<{ rotating: boolean }>;
}

/** Releases the phone's portrait lock (tablets aren't locked); the returned function locks portrait again, resolving once the screen is upright when rotating back. */
export function unlockOrientation(): () => Promise<void> {
  if (!inShell()) return () => Promise.resolve();
  const lock = registerPlugin<OrientationLockPlugin>('OrientationLock');
  void lock.unlock().catch(() => {});
  return async () => {
    const { rotating } = await lock.lock().catch(() => ({ rotating: false }));
    if (rotating) await untilUpright();
  };
}

function untilUpright(): Promise<void> {
  return new Promise((resolve) => {
    const finish = () => {
      window.removeEventListener('resize', check);
      window.clearTimeout(timer);
      resolve();
    };
    const check = () => {
      if (window.innerHeight >= window.innerWidth) finish();
    };
    const timer = window.setTimeout(finish, 1500);
    window.addEventListener('resize', check);
    check();
  });
}

/**
 * Keeps the phone / desktop layout as is meanwhile (rotating a phone to view an image doesn't switch the layout behind it); returns a release function.
 * The layout mode lives in the host, and the SDK can't lock it yet, so it isn't locked for now (the page behind may switch to the desktop layout in landscape).
 */
export function holdLayoutMode(): () => void {
  return () => {};
}
