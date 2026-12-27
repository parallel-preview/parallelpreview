import { describe, expect, it } from 'vitest';
import { clampPan, fillSize, markPanHintSeen, PAN_HINT_KEY, pointOnImage, readPanHintSeen, REPORT_FILL_MAX, reportFit, screenRect } from './reportView';

// A 390x844 phone with the caption on one line leaves a drawing area of about 366x420 after padding
const phoneStage = { width: 366, height: 420 };

describe('reportFit', () => {
  it('fills the width for images taller than the drawing area: a single draft phone, a portrait screenshot, a long schema table', () => {
    expect(reportFit({ width: 360, height: 860 }, phoneStage)).toBe('width');
    expect(reportFit({ width: 780, height: 1688 }, phoneStage)).toBe('width');
    expect(reportFit({ width: 702, height: 838 }, phoneStage)).toBe('width');
  });

  it('keeps wide images whole: a landscape screenshot, a whole draft image', () => {
    expect(reportFit({ width: 1280, height: 800 }, phoneStage)).toBe('contain');
    expect(reportFit({ width: 1200, height: 900 }, phoneStage)).toBe('contain');
    expect(reportFit({ width: 0, height: 0 }, phoneStage)).toBe('contain');
    expect(reportFit({ width: 360, height: 860 }, { width: 0, height: 0 })).toBe('contain');
  });

  it('does not stretch across a desktop window: the filled width stops at a large phone', () => {
    expect(fillSize({ width: 360, height: 860 }, { width: 1250, height: 500 })).toEqual({ width: REPORT_FILL_MAX, height: REPORT_FILL_MAX * 860 / 360 });
    expect(reportFit({ width: 360, height: 860 }, { width: 1250, height: 500 })).toBe('width');
    expect(reportFit({ width: 800, height: 600 }, { width: 1250, height: 500 })).toBe('contain');
  });
});

describe('clampPan', () => {
  const content = fillSize({ width: 360, height: 860 }, phoneStage); // 366 × 874.3

  it('starts at the top and stops when the bottom edge reaches the bottom of the drawing area', () => {
    expect(clampPan({ scale: 1, x: 0, y: 0 }, content, phoneStage)).toEqual({ scale: 1, x: 0, y: 0 });
    expect(clampPan({ scale: 1, x: 0, y: 50 }, content, phoneStage).y).toBe(0);
    const bottom = clampPan({ scale: 1, x: 0, y: -2000 }, content, phoneStage);
    expect(bottom.y).toBeCloseTo(phoneStage.height - content.height);
    expect(clampPan({ scale: 1, x: 40, y: -100 }, content, phoneStage)).toEqual({ scale: 1, x: 0, y: -100 });
  });

  it('lets a zoomed image move sideways only as far as its edges', () => {
    const zoomed = clampPan({ scale: 2, x: 999, y: 9999 }, content, phoneStage);
    // Zoomed 2x around the centre and dragged fully right and down: the left and top edges sit exactly on the drawing area, no blank space
    expect(screenRect({ left: 0, top: 0, width: content.width, height: content.height }, zoomed).left).toBeCloseTo(0);
    expect(screenRect({ left: 0, top: 0, width: content.width, height: content.height }, zoomed).top).toBeCloseTo(0);
  });

  it('stops a zoomed image at the bottom-right edges too', () => {
    const zoomed = clampPan({ scale: 2, x: -9999, y: -9999 }, content, phoneStage);
    const rect = screenRect({ left: 0, top: 0, width: content.width, height: content.height }, zoomed);
    expect(rect.left + rect.width).toBeCloseTo(phoneStage.width);
    expect(rect.top + rect.height).toBeCloseTo(phoneStage.height);
  });

  it('keeps an image narrower than the area centred and top-aligned', () => {
    const stage = { width: 1250, height: 500 };
    const narrow = fillSize({ width: 360, height: 860 }, stage);
    expect(clampPan({ scale: 1, x: 300, y: 0 }, narrow, stage)).toEqual({ scale: 1, x: 0, y: 0 });
  });
});

describe('marks land on the original image after zooming and panning', () => {
  // A single draft screen 360x860 fills the 366 width; dragged up 300px, then zoomed 2x
  const natural = { width: 360, height: 860 };
  const content = fillSize(natural, phoneStage);
  const layout = { left: 12, top: 100, width: content.width, height: content.height };

  it('maps a finger position to the same original pixel the user sees under it', () => {
    const view = { scale: 1, x: 0, y: -300 };
    const rect = screenRect(layout, view);
    // Pointer at screen y=250: the image moved up 300, so it is 250-100+300=450px on the unscaled image
    const p = pointOnImage({ x: 12 + content.width / 2, y: 250 }, rect);
    expect(p.x).toBeCloseTo(0.5);
    expect(p.y * natural.height).toBeCloseTo(450 * natural.height / content.height);
  });

  it('keeps the original-pixel position when zoomed in', () => {
    const view = { scale: 2, x: 0, y: -300 };
    const rect = screenRect(layout, view);
    // Where the image point originally at (x=90px, y=430px) lands on screen after zooming
    const sx = rect.left + 90 / natural.width * rect.width, sy = rect.top + 430 / natural.height * rect.height;
    const p = pointOnImage({ x: sx, y: sy }, rect);
    expect(p.x * natural.width).toBeCloseTo(90);
    expect(p.y * natural.height).toBeCloseTo(430);
  });

  it('pins points outside the image to its edge', () => {
    const rect = screenRect(layout, { scale: 1, x: 0, y: 0 });
    expect(pointOnImage({ x: -50, y: 5000 }, rect)).toEqual({ x: 0, y: 1 });
  });
});

describe('pan hint', () => {
  it('shows until the first drag and survives storage that cannot be read', () => {
    const data = new Map<string, string>();
    const storage = { getItem: (key: string) => data.get(key) ?? null, setItem: (key: string, value: string) => { data.set(key, value); } };
    expect(readPanHintSeen(storage)).toBe(false);
    markPanHintSeen(storage);
    expect(data.get(PAN_HINT_KEY)).toBe('1');
    expect(readPanHintSeen(storage)).toBe(true);
    const broken = { getItem: () => { throw new Error('blocked'); }, setItem: () => { throw new Error('blocked'); } };
    expect(readPanHintSeen(broken)).toBe(false);
    expect(() => markPanHintSeen(broken)).not.toThrow();
  });
});
