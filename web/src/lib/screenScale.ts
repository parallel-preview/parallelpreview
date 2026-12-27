// Downscale factor for the box screen stream (boxd's ?scale=, an integer 1-8; frames are sent at full size divided by it).
// The box screen is 1280x800 at full size (screenSize in the sandbox server's box display).
export const BOX_SCREEN_WIDTH = 1280;

// List thumbnails: the frame width must cover the cell's real pixels (CSS width x devicePixelRatio), hence floor;
// but always at least half size: watching the stream counts as the box's outbound traffic (billed in credits), and a
// full-size JPEG is about 120-220 KB versus about 35-60 KB at half size.
// A full-width phone card (about 1000 real pixels) gets 2 (640 wide); a 200px desktop card gets 3 on a 2x screen, 4 on 1x.
export function thumbnailScale(cssWidth: number, devicePixelRatio: number, min = 2, max = 4): number {
  if (!(cssWidth > 0) || !(devicePixelRatio > 0)) return max;
  const ideal = Math.floor(BOX_SCREEN_WIDTH / (cssWidth * devicePixelRatio));
  return Math.min(max, Math.max(min, ideal));
}
