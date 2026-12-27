// "Use it" in a browser: ParallelPreview's /use page (on the app's domains, APP_HOSTS in config/api) opens the product
// (the box URL) in an iframe in its upper part, with record, screenshot and done buttons below.
// Recording, transcription, circling and sending all happen on the ParallelPreview page; the product page
// (review-capture.js) only reports its activity log, renders the current screen as an image, and records the page
// structure with rrweb while recording.
// Each side accepts messages only from the other side's origin and window.

export type AppToPage =
  // The ParallelPreview page says hello every time the iframe loads a page (the /_sbx/review.js that boxd inserts
  // into the product page loads review-capture.js from the ParallelPreview origin only once it receives this), and
  // also answers the product page's hello: the product page stops saying hello once it hears back.
  | { psbx: 'review-app'; type: 'hello' }
  | { psbx: 'review-app'; type: 'shot'; id: string }
  // While recording, the product page records the page structure with rrweb (replay) and hands over the rest when
  // it stops.
  | { psbx: 'review-app'; type: 'replay'; on: boolean }
  // Laser pointer: while on, clicks and touches in the product page only draw and do not operate the product; each
  // stroke goes into the activity log (kind: laser).
  | { psbx: 'review-app'; type: 'laser'; on: boolean }
  // Whether the product hears: when off, the product's open microphones receive silence and everything else works as
  // usual (__psbxReviewHear in reviewTelemetry).
  | { psbx: 'review-app'; type: 'hear'; on: boolean };

export type PageToApp =
  // Every page load (navigation within the product, refresh) says hello again, and the ParallelPreview page restates
  // the current state.
  // features: what this version of the product page can do (laser).
  | { psbx: 'review-page'; type: 'hello'; features?: string[] }
  | { psbx: 'review-page'; type: 'events'; events: unknown[] }
  | { psbx: 'review-page'; type: 'replay'; events: unknown[] }
  | { psbx: 'review-page'; type: 'shot'; id: string; image?: Blob; error?: string };

export function isAppToPage(data: unknown): data is AppToPage {
  return !!data && typeof data === 'object' && (data as { psbx?: unknown }).psbx === 'review-app';
}

export function isPageToApp(data: unknown): data is PageToApp {
  return !!data && typeof data === 'object' && (data as { psbx?: unknown }).psbx === 'review-page';
}

// The product URL that the iframe opens for boxes on an older image (control's reviewBar):
// #psbx-review=frame&psbx-app=<ParallelPreview origin>, appended to the end of any existing fragment (removing it
// restores the product's own hash route). That version of the /_sbx/review.js boxd inserts into HTML pages only
// recognizes this, and loads review-capture.js from the ParallelPreview origin when it sees it.
export function reviewFrameUrl(url: string, appOrigin: string): string {
  const params = new URLSearchParams({ 'psbx-review': 'frame', 'psbx-app': appOrigin });
  return `${url}${url.includes('#') ? '&' : '#'}${params.toString()}`;
}
