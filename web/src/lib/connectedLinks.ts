// connectedLinks.ts — links and device checks for the "Connected" page (/connected) and the one-time sign-in code page (/m/<code>).
//   Android  /m/<code> is an App Link: with the app installed it opens the app, and the shell exchanges the code for a sign-in to the same account;
//            in a browser, intent:// launches the app, or goes to Google Play when it isn't installed, with referrer login=<code>, read on first launch to sign in.
//   iPhone   the app is still in TestFlight and can't carry the sign-in: install TestFlight first, then install through the public test link, and sign in as usual.
//   The code is only redeemed in the app, never by the browser page.
const ANDROID_PACKAGE = 'com.parallelsandbox.app';
const HANDOFF_CODE = /^[A-Za-z0-9_-]{32}$/;

export const TESTFLIGHT_APP_URL = 'https://apps.apple.com/app/testflight/id899247664';
export const TESTFLIGHT_JOIN_URL = 'https://testflight.apple.com/join/Uv3YTHRv';

export type ConnectedDevice = 'app' | 'android' | 'iphone' | 'computer';

// Safari on iPadOS claims to be Macintosh; tell it apart by touch points (same as designAccess)
export function connectedDevice(nav: { userAgent: string; maxTouchPoints?: number }, inApp: boolean): ConnectedDevice {
  if (inApp) return 'app';
  const ua = nav.userAgent;
  if (/Android/i.test(ua)) return 'android';
  if (/iPhone|iPad|iPod/i.test(ua) || (/Macintosh/i.test(ua) && (nav.maxTouchPoints || 0) > 1)) return 'iphone';
  return 'computer';
}

export function isHandoffCode(code: string | null | undefined): code is string {
  return !!code && HANDOFF_CODE.test(code);
}

/** The code in the /m/<code> page URL */
export function handoffCodeFromPath(pathname: string): string | null {
  const code = pathname.match(/^\/m\/([^/]+)\/?$/)?.[1];
  return isHandoffCode(code) ? code : null;
}

/** Content of the Android QR on the desktop page: /m/<code> on the app domain (origin is this page's; both app domains are App Links) */
export function handoffPageUrl(origin: string, code: string): string {
  return `${origin.replace(/\/+$/, '')}/m/${code}`;
}

/** ParallelPreview's Google Play page, with the one-time sign-in code in referrer */
export function playStoreUrl(code?: string): string {
  const url = new URL('https://play.google.com/store/apps/details');
  url.searchParams.set('id', ANDROID_PACKAGE);
  if (code) url.searchParams.set('referrer', `login=${code}`);
  return url.toString();
}

/** Android browsers: open the app if installed (with /m/<code>), otherwise go to Google Play (code in referrer) */
export function androidOpenUrl(host: string, code: string): string {
  return `intent://${host}/m/${code}#Intent;scheme=https;package=${ANDROID_PACKAGE};S.browser_fallback_url=${encodeURIComponent(playStoreUrl(code))};end`;
}

/** URL of the "Connected" page; name is the AI tool's name */
export function connectedPagePath(name?: string | null): string {
  const clean = cleanClientName(name);
  return clean ? `/connected?client=${encodeURIComponent(clean)}` : '/connected';
}

/** AI tool name (?client=, the client_name registered via OAuth): control characters removed, capped at 60 characters; empty string if none */
export function cleanClientName(name?: string | null): string {
  return (name || '').replace(/[\u0000-\u001f\u007f]/g, '').trim().slice(0, 60);
}
