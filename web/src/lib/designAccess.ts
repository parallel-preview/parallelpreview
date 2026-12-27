// designAccess.ts: links between the design page and the mobile app.
//   Into the app: Universal Links and App Links (https://<domain>/design/<id> on the app's domains; see APP_HOSTS
//            in config/api) and parallelsandbox://design/<id> all open that design page (lib/nativeShell.ts).
//   Open in app: the public design page in a mobile browser (Safari, Chrome, or a web view inside a chat app)
//            wakes the app with parallelsandbox://design/<id>; Android uses intent:// carrying the original URL,
//            so people without the app stay on this page.
import { isAppLinkHost } from '../config/api';

const DESIGN_ID = /^dsg_[A-Za-z0-9_-]+$/;
const ANDROID_PACKAGE = 'com.parallelsandbox.app';

export function designIdFromAppLink(url: string): string | null {
  const value = url.trim();
  const web = value.match(/^https:\/\/([^/?#]+)\/design\/([^/?#]+)\/?(?:[?#].*)?$/i);
  const id = (web && isAppLinkHost(web[1]) ? web[2] : undefined)
    ?? value.match(/^parallelsandbox:\/\/design\/([^/?#]+)\/?(?:[?#].*)?$/i)?.[1];
  return id && DESIGN_ID.test(id) ? id : null;
}

// The "Open in app" link: iPhone and iPad use the custom scheme, Android uses intent:// (falling back to `here` if
// the app cannot take it); a computer has no app to wake, so null.
// Safari on iPadOS identifies as Macintosh, so touch points tell them apart.
export function openInAppLink(designId: string, here: string, nav: { userAgent: string; maxTouchPoints?: number }): string | null {
  if (!DESIGN_ID.test(designId)) return null;
  const ua = nav.userAgent;
  if (/Android/i.test(ua)) {
    return `intent://design/${designId}#Intent;scheme=parallelsandbox;package=${ANDROID_PACKAGE};S.browser_fallback_url=${encodeURIComponent(here)};end`;
  }
  if (/iPhone|iPad|iPod/i.test(ua) || (/Macintosh/i.test(ua) && (nav.maxTouchPoints || 0) > 1)) return `parallelsandbox://design/${designId}`;
  return null;
}
