import { describe, expect, it } from 'vitest';
import { RectStabilizer, SAMPLE_HEIGHT, SAMPLE_WIDTH, detectContent, detectContentRect, refineFrameRect, toFrameRect, type Rect } from '../../src/lib/contentRect';

// All screens are synthetic RGBA (sample image 320x200, box screen 1280x800).

function solid(width: number, height: number, rgb: [number, number, number]) {
  const data = new Uint8Array(width * height * 4);
  for (let i = 0; i < width * height; i += 1) data.set([...rgb, 255], i * 4);
  return data;
}

function paint(data: Uint8Array, width: number, rect: Rect, rgb: [number, number, number]) {
  for (let y = rect.y; y < rect.y + rect.height; y += 1) {
    for (let x = rect.x; x < rect.x + rect.width; x += 1) data.set([...rgb, 255], (y * width + x) * 4);
  }
}

describe('detectContentRect', () => {
  it('window away from the edges (scrcpy at 60,30): crops same-colored top and left together, not within two cells of the edge', () => {
    const data = solid(SAMPLE_WIDTH, SAMPLE_HEIGHT, [0, 0, 0]);
    paint(data, SAMPLE_WIDTH, { x: 15, y: 8, width: 88, height: 190 }, [40, 44, 52]);
    expect(detectContentRect(data, SAMPLE_WIDTH, SAMPLE_HEIGHT)).toEqual({ x: 15, y: 8, width: 88, height: 192 });
  });

  it('a 1px gray border around the screen does not affect detection', () => {
    const data = solid(SAMPLE_WIDTH, SAMPLE_HEIGHT, [255, 255, 255]);
    paint(data, SAMPLE_WIDTH, { x: 0, y: 0, width: 97, height: 200 }, [246, 246, 243]);
    paint(data, SAMPLE_WIDTH, { x: 319, y: 0, width: 1, height: 200 }, [192, 192, 192]);
    expect(detectContentRect(data, SAMPLE_WIDTH, SAMPLE_HEIGHT)).toEqual({ x: 0, y: 0, width: 97, height: 200 });
  });

  it('blank except for one small thing: no crop', () => {
    const data = solid(SAMPLE_WIDTH, SAMPLE_HEIGHT, [0, 0, 0]);
    paint(data, SAMPLE_WIDTH, { x: 150, y: 90, width: 6, height: 8 }, [255, 255, 255]);
    expect(detectContentRect(data, SAMPLE_WIDTH, SAMPLE_HEIGHT)).toBeNull();
  });
});

describe('toFrameRect', () => {
  it('maps back to 1280x800 with one extra cell on each side', () => {
    expect(toFrameRect({ x: 0, y: 0, width: 125, height: 200 }, 1280, 800)).toEqual({ x: 0, y: 0, width: 504, height: 800 });
    expect(toFrameRect({ x: 15, y: 8, width: 88, height: 190 }, 1280, 800)).toEqual({ x: 56, y: 28, width: 360, height: 768 });
  });
});

// Shrink a 1280x800 screen into the sample image (each 4x4 block averaged into one cell, blending colors like drawImage downscaling).
function downsample(frame: Uint8Array, width: number, height: number) {
  const fx = width / SAMPLE_WIDTH;
  const fy = height / SAMPLE_HEIGHT;
  const out = new Uint8Array(SAMPLE_WIDTH * SAMPLE_HEIGHT * 4);
  for (let y = 0; y < SAMPLE_HEIGHT; y += 1) {
    for (let x = 0; x < SAMPLE_WIDTH; x += 1) {
      const sum = [0, 0, 0];
      for (let dy = 0; dy < fy; dy += 1) {
        for (let dx = 0; dx < fx; dx += 1) {
          const i = ((y * fy + dy) * width + x * fx + dx) * 4;
          sum[0] += frame[i];
          sum[1] += frame[i + 1];
          sum[2] += frame[i + 2];
        }
      }
      out.set([...sum.map((v) => Math.round(v / (fx * fy))), 255], (y * SAMPLE_WIDTH + x) * 4);
    }
  }
  return out;
}

function reader(frame: Uint8Array, width: number) {
  return (x: number, y: number, w: number, h: number) => {
    const out = new Uint8Array(w * h * 4);
    for (let row = 0; row < h; row += 1) out.set(frame.subarray(((y + row) * width + x) * 4, ((y + row) * width + x + w) * 4), row * w * 4);
    return out;
  };
}

describe('refineFrameRect', () => {
  // Window smaller than the screen (800x500 on 1280x800, and 503x697 off the sample grid): full resolution finds the real edge without extra black border
  for (const win of [{ x: 0, y: 0, width: 800, height: 500 }, { x: 0, y: 0, width: 503, height: 697 }, { x: 61, y: 30, width: 357, height: 741 }]) {
    it(`${win.width}x${win.height} at ${win.x},${win.y}`, () => {
      const frame = solid(1280, 800, [0, 0, 0]);
      paint(frame, 1280, win, [240, 240, 236]);
      paint(frame, 1280, { x: win.x + 20, y: win.y + 40, width: win.width - 40, height: 30 }, [30, 90, 200]);
      const detection = detectContent(downsample(frame, 1280, 800), SAMPLE_WIDTH, SAMPLE_HEIGHT);
      expect(detection).not.toBeNull();
      const coarse = toFrameRect(detection!.rect, 1280, 800);
      const refined = refineFrameRect(coarse, detection!, reader(frame, 1280), 1280, 800);
      expect(refined).toEqual(win);
    });
  }

  it('leaves an edge alone when its band is all background', () => {
    const frame = solid(1280, 800, [0, 0, 0]);
    const detection = { rect: { x: 0, y: 0, width: 200, height: 200 }, background: [0, 0, 0] as [number, number, number], sides: ['right' as const] };
    const coarse = { x: 0, y: 0, width: 804, height: 800 };
    expect(refineFrameRect(coarse, detection, reader(frame, 1280), 1280, 800)).toEqual(coarse);
  });
});

describe('RectStabilizer', () => {
  it('uses the first frame directly, then changes only after two matching frames in a row', () => {
    const s = new RectStabilizer();
    const a = { x: 0, y: 0, width: 125, height: 200 };
    const b = { x: 0, y: 0, width: 200, height: 200 };
    expect(s.update(a)).toEqual(a);
    expect(s.update(b)).toEqual(a);
    expect(s.update(b)).toEqual(b);
    expect(s.update(null)).toEqual(b);
    expect(s.update(b)).toEqual(b);
    expect(s.update(null)).toEqual(b);
    expect(s.update(null)).toBeNull();
  });

  it('treats differences within two cells as the same area', () => {
    const s = new RectStabilizer();
    const a = { x: 0, y: 0, width: 125, height: 200 };
    s.update(a);
    expect(s.update({ x: 0, y: 0, width: 127, height: 200 })).toEqual(a);
  });
});
