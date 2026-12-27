// frameSize: the intrinsic pixel size of a screen element. Takeover coordinate mapping relies on it, so both <img> and
// <canvas> sources must be handled.
export function frameSize(el: HTMLImageElement | HTMLCanvasElement): { width: number; height: number } {
  return el instanceof HTMLCanvasElement
    ? { width: el.width, height: el.height }
    : { width: el.naturalWidth, height: el.naturalHeight };
}
