// Fixed colors that don't follow light/dark mode: annotation strokes and the white behind screenshots and review pages. They are drawn on canvas, screenshots or the box screen, independent of the app theme.

/** Annotation strokes and numbers in the report editor */
export const MARK_RED = '#ee3636';
/** White behind screenshots, number halos, and review pages before they load */
export const PAPER_WHITE = '#ffffff';
/** Black border around the draft in the draft viewer (the recorded view while looking at a draft): drawn into the canvas and recorded into the video */
export const VIEWER_BLACK = '#000000';
/** Spots to look at (green boxes) and "Step N" on each screenshot of the AI's self-test: the same green as the handover long image, in both light and dark */
export const LOOK_GREEN = '#16a34a';
