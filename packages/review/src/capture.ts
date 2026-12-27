// What a page under review runs (review-capture.js): screenshots of the viewport, the laser pointer and
// recording hints. No React, no UI: small enough to load into any product page.
export { shootViewport } from './domShot';
export { installReviewLaser, pageLaser } from './laser';
export { recordScrollAnchors, replayInputMasking } from './replayCapture';
