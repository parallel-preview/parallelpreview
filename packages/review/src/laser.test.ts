// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { installReviewLaser, laserScrolls, reviewLaserScript, type LaserStroke } from './laser';

function pointer(target: EventTarget, type: string, x: number, y: number, id = 1) {
  const event = new MouseEvent(type, { clientX: x, clientY: y, bubbles: true, cancelable: true, button: 0 });
  Object.defineProperty(event, 'pointerId', { value: id });
  Object.defineProperty(event, 'pointerType', { value: 'touch' });
  target.dispatchEvent(event);
  return event;
}

const layer = () => document.querySelector<HTMLElement>('[data-review-laser]')!;

// jsdom has no Touch: providing touches is enough (the laser only reads clientX, clientY)
function touch(target: EventTarget, type: string, points: Array<[number, number]>) {
  const event = new Event(type, { bubbles: true, cancelable: true });
  Object.defineProperty(event, 'touches', { value: points.map(([clientX, clientY]) => ({ clientX, clientY })) });
  target.dispatchEvent(event);
  return event;
}
// A scrollable list under the fingers (jsdom has no layout: sizes are stubbed)
function scrollBox() {
  const box = document.createElement('div');
  box.style.overflowY = 'auto';
  document.body.append(box);
  Object.defineProperty(box, 'scrollHeight', { value: 2000 });
  Object.defineProperty(box, 'clientHeight', { value: 500 });
  const scrollBy = vi.fn();
  box.scrollBy = scrollBy as unknown as typeof box.scrollBy;
  document.elementFromPoint = () => box;
  return { box, scrollBy };
}

beforeEach(() => {
  vi.stubGlobal('innerWidth', 400);
  vi.stubGlobal('innerHeight', 800);
  vi.stubGlobal('requestAnimationFrame', (callback: FrameRequestCallback) => setTimeout(() => callback(0), 0));
});
afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
  delete (document as { elementFromPoint?: unknown }).elementFromPoint;
  document.body.innerHTML = '';
  delete (window as { __psbxReviewLaser?: unknown }).__psbxReviewLaser;
  delete (window as { __psbxReviewAdd?: unknown }).__psbxReviewAdd;
});

describe('review laser', () => {
  it('only takes input while on, and reports each stroke in 0-1 coordinates', () => {
    const strokes: LaserStroke[] = [];
    const laser = installReviewLaser(window, { onStroke: (stroke) => strokes.push(stroke) });
    expect(layer().style.pointerEvents).toBe('none');
    laser.set(true);
    expect(layer().style.pointerEvents).toBe('auto');
    const down = pointer(layer(), 'pointerdown', 100, 200);
    expect(down.defaultPrevented).toBe(true);
    pointer(layer(), 'pointermove', 200, 400);
    pointer(layer(), 'pointerup', 200, 400);
    expect(strokes).toHaveLength(1);
    expect(strokes[0].points).toEqual([[0.25, 0.25], [0.5, 0.5]]);
    expect(layer().querySelectorAll('path')).toHaveLength(2);
    laser.set(false);
    expect(layer().style.pointerEvents).toBe('none');
    laser.destroy();
    expect(document.querySelector('[data-review-laser]')).toBeNull();
  });

  it('fades each line after it is released, then removes it', async () => {
    vi.useFakeTimers();
    const laser = installReviewLaser(window);
    laser.set(true);
    pointer(layer(), 'pointerdown', 10, 10);
    pointer(layer(), 'pointerup', 10, 10);
    const group = layer().querySelector('g')!;
    // Holds for 1.2s first (same in the replay: opacity changes 1.2s later), then starts fading
    await vi.advanceTimersByTimeAsync(1100);
    expect(group.style.opacity).toBe('');
    await vi.advanceTimersByTimeAsync(150);
    expect(group.style.opacity).toBe('0');
    expect(group.style.transition).toContain('800ms');
    await vi.advanceTimersByTimeAsync(900);
    expect(layer().querySelector('g')).toBeNull();
  });

  it('paints visible lines into a recording frame, scaled to the frame', () => {
    const laser = installReviewLaser(window);
    laser.set(true);
    pointer(layer(), 'pointerdown', 0, 0);
    pointer(layer(), 'pointermove', 400, 800);
    const calls: string[] = [];
    const ctx = {
      save: () => {}, restore: () => {}, beginPath: () => {}, stroke: () => {}, strokeStyle: '', lineCap: '', lineJoin: '',
      moveTo: (x: number, y: number) => calls.push(`moveTo(${x},${y})`),
      lineTo: (x: number, y: number) => calls.push(`lineTo(${x},${y})`),
      set lineWidth(value: number) { calls.push(`lineWidth=${value}`); },
    } as unknown as CanvasRenderingContext2D;
    laser.paint(ctx, 800, 1600);
    expect(calls).toContain('moveTo(0,0)');
    expect(calls).toContain('lineTo(800,1600)');
    // A 4px line is 8px on a frame twice the size
    expect(calls).toContain('lineWidth=8');
  });

  // Layout: one node card (title, subtitle) plus another text outside it; jsdom has no layout, so elementFromPoint and
  // element positions are stubbed.
  function layout() {
    const box = (el: Element, left: number, top: number, width: number, height: number) => {
      el.getBoundingClientRect = () => ({ left, top, width, height, right: left + width, bottom: top + height, x: left, y: top, toJSON: () => ({}) }) as DOMRect;
      return el;
    };
    const page = box(document.createElement('div'), 0, 0, 400, 800);
    const card = box(document.createElement('div'), 50, 100, 200, 100);
    const title = box(Object.assign(document.createElement('span'), { textContent: '籌碼選股員' }), 60, 110, 100, 20);
    const sub = box(Object.assign(document.createElement('span'), { textContent: '1 個技能' }), 60, 150, 80, 20);
    const other = box(Object.assign(document.createElement('span'), { textContent: '別的節點' }), 300, 500, 80, 20);
    card.append(title, sub);
    page.append(card, other);
    document.body.append(page);
    const order = [title, sub, other, card, page];
    document.elementFromPoint = (x: number, y: number) => order.find((el) => {
      const r = el.getBoundingClientRect();
      return x >= r.left && x <= r.right && y >= r.top && y <= r.bottom;
    }) ?? null;
    return { title, sub, other, card };
  }

  it('a circle points at the labelled elements inside it, not the box around them', () => {
    const { title, sub } = layout();
    const strokes: LaserStroke[] = [];
    const laser = installReviewLaser(window, { onStroke: (stroke) => strokes.push(stroke) });
    laser.set(true);
    const around = Array.from({ length: 25 }, (_, i) => [150 + 110 * Math.cos((i / 24) * 2 * Math.PI), 150 + 110 * Math.sin((i / 24) * 2 * Math.PI)]);
    pointer(layer(), 'pointerdown', around[0][0], around[0][1]);
    for (const [x, y] of around.slice(1)) pointer(layer(), 'pointermove', x, y);
    pointer(layer(), 'pointerup', around[24][0], around[24][1]);
    expect(strokes[0].shape).toBe('circle');
    expect(strokes[0].targets).toEqual([title, sub]);
    expect(strokes[0].target).toBe(title);
    laser.destroy();
  });

  it('a circle around a tab takes the tab, not the count badge inside it as a second target', () => {
    const box = (el: Element, left: number, top: number, width: number, height: number) => {
      el.getBoundingClientRect = () => ({ left, top, width, height, right: left + width, bottom: top + height, x: left, y: top, toJSON: () => ({}) }) as DOMRect;
      return el;
    };
    const tab = box(Object.assign(document.createElement('button'), { textContent: '게시 예정 ' }), 100, 140, 120, 30);
    const badge = box(Object.assign(document.createElement('span'), { textContent: '0' }), 190, 145, 20, 20);
    tab.append(badge);
    document.body.append(tab);
    document.elementFromPoint = (x: number, y: number) => [badge, tab].find((el) => {
      const r = el.getBoundingClientRect();
      return x >= r.left && x <= r.right && y >= r.top && y <= r.bottom;
    }) ?? null;
    const strokes: LaserStroke[] = [];
    const laser = installReviewLaser(window, { onStroke: (stroke) => strokes.push(stroke) });
    laser.set(true);
    const around = Array.from({ length: 25 }, (_, i) => [160 + 90 * Math.cos((i / 24) * 2 * Math.PI), 155 + 60 * Math.sin((i / 24) * 2 * Math.PI)]);
    pointer(layer(), 'pointerdown', around[0][0], around[0][1]);
    for (const [x, y] of around.slice(1)) pointer(layer(), 'pointermove', x, y);
    pointer(layer(), 'pointerup', around[24][0], around[24][1]);
    expect(strokes[0].shape).toBe('circle');
    expect(strokes[0].targets).toEqual([tab]);
    laser.destroy();
  });

  it('a line points at what it crosses, in the order it was drawn', () => {
    const { title } = layout();
    const strokes: LaserStroke[] = [];
    const laser = installReviewLaser(window, { onStroke: (stroke) => strokes.push(stroke) });
    laser.set(true);
    pointer(layer(), 'pointerdown', 62, 125);
    pointer(layer(), 'pointermove', 120, 125);
    pointer(layer(), 'pointerup', 158, 125);
    expect(strokes[0].shape).toBe('line');
    expect(strokes[0].targets).toEqual([title]);
    // A dot where there is no text: no element with text is hit, so target is the element beneath
    pointer(layer(), 'pointerdown', 230, 180);
    pointer(layer(), 'pointerup', 230, 180);
    expect(strokes[1].shape).toBe('dot');
    expect(strokes[1].targets).toEqual([]);
    expect(strokes[1].target?.tagName).toBe('DIV');
    laser.destroy();
  });

  it('the injected script installs the page laser and records strokes into the page telemetry', () => {
    const added: Record<string, unknown>[] = [];
    (window as { __psbxReviewAdd?: (event: Record<string, unknown>) => void }).__psbxReviewAdd = (event) => added.push(event);
    new Function(reviewLaserScript(true))();
    expect(typeof (window as { __psbxReviewLaser?: unknown }).__psbxReviewLaser).toBe('function');
    expect(layer().style.pointerEvents).toBe('auto');
    pointer(layer(), 'pointerdown', 40, 80);
    pointer(layer(), 'pointerup', 40, 80);
    expect(added).toEqual([expect.objectContaining({ kind: 'laser', points: [[0.1, 0.1]], shape: 'dot', targets: [] })]);
    // Nothing beneath at all: no target is recorded
    expect(added[0]).not.toHaveProperty('target');
    // Injecting again only toggles; it does not add a second layer
    new Function(reviewLaserScript(false))();
    expect(document.querySelectorAll('[data-review-laser]')).toHaveLength(1);
    expect(layer().style.pointerEvents).toBe('none');
  });

  // Circling a stamp on a list of cards: the stamp is tilted and larger than the circle, the circle only covers its lower
  // left corner, and the circle's bottom edge touches the next card's heading (window 500x705).
  function stampLayout() {
    vi.stubGlobal('innerWidth', 500);
    vi.stubGlobal('innerHeight', 705);
    const box = (el: Element, left: number, top: number, width: number, height: number) => {
      el.getBoundingClientRect = () => ({ left, top, width, height, right: left + width, bottom: top + height, x: left, y: top, toJSON: () => ({}) }) as DOMRect;
      return el;
    };
    const card = box(document.createElement('div'), 26, 0, 448, 705);
    const stamp = box(Object.assign(document.createElement('span'), { className: 'card-stamp', textContent: '已決定：教怎麼關' }), 306, 483, 160, 46);
    const heading = box(Object.assign(document.createElement('h3'), { textContent: '五星評論：回覆要不要附上新功能連結？' }), 28, 542, 444, 29);
    card.append(stamp, heading);
    document.body.append(card);
    const order = [stamp, heading, card];
    document.elementFromPoint = (x: number, y: number) => order.find((el) => {
      const r = el.getBoundingClientRect();
      return x >= r.left && x <= r.right && y >= r.top && y <= r.bottom;
    }) ?? null;
    const drawn = [[0.69, 0.765], [0.659, 0.765], [0.638, 0.763], [0.614, 0.754], [0.594, 0.745], [0.585, 0.735], [0.585, 0.73], [0.596, 0.723], [0.622, 0.718],
      [0.648, 0.715], [0.677, 0.714], [0.699, 0.718], [0.715, 0.725], [0.72, 0.737], [0.72, 0.746], [0.715, 0.76], [0.703, 0.774], [0.688, 0.785], [0.672, 0.791],
      [0.646, 0.792], [0.637, 0.785], [0.626, 0.767]].map(([x, y]) => [x * 500, y * 705]);
    const draw = () => {
      pointer(layer(), 'pointerdown', drawn[0][0], drawn[0][1]);
      for (const [x, y] of drawn.slice(1)) pointer(layer(), 'pointermove', x, y);
      pointer(layer(), 'pointerup', drawn[drawn.length - 1][0], drawn[drawn.length - 1][1]);
    };
    return { stamp, heading, draw };
  }

  it('a circle smaller than what it is drawn on points at what it covers most', () => {
    const { stamp, heading, draw } = stampLayout();
    const strokes: LaserStroke[] = [];
    const laser = installReviewLaser(window, { onStroke: (stroke) => strokes.push(stroke) });
    laser.set(true);
    draw();
    expect(strokes[0].shape).toBe('circle');
    expect(strokes[0].targets).toEqual([stamp, heading]);
    expect(strokes[0].target).toBe(stamp);
    laser.destroy();
  });

  it('the page laser records what it points at with a findable selector and its text', () => {
    const { draw } = stampLayout();
    const added: Record<string, unknown>[] = [];
    (window as { __psbxReviewAdd?: (event: Record<string, unknown>) => void }).__psbxReviewAdd = (event) => added.push(event);
    new Function(reviewLaserScript(true))();
    draw();
    const stamp = { selector: 'span.card-stamp', text: '已決定：教怎麼關' };
    expect(added).toEqual([expect.objectContaining({ kind: 'laser', shape: 'circle', target: stamp,
      targets: [stamp, { selector: 'h3', text: '五星評論：回覆要不要附上新功能連結？' }] })]);
  });
  it('two fingers scroll the page under the laser, and the stroke the first finger started does not count', () => {
    const strokes: LaserStroke[] = [];
    const { scrollBy } = scrollBox();
    const laser = installReviewLaser(window, { onStroke: (stroke) => strokes.push(stroke) });
    laser.set(true);
    pointer(layer(), 'pointerdown', 100, 300, 1);
    expect(layer().querySelector('g')).not.toBeNull();
    const start = touch(layer(), 'touchstart', [[100, 300], [200, 300]]);
    expect(start.defaultPrevented).toBe(true);
    expect(layer().querySelector('g')).toBeNull();
    touch(layer(), 'touchmove', [[100, 250], [200, 250]]);
    expect(scrollBy).toHaveBeenLastCalledWith(0, 50);
    // A late pointerdown from the second finger does not start a new stroke
    pointer(layer(), 'pointerdown', 200, 250, 2);
    pointer(layer(), 'pointermove', 200, 200, 2);
    expect(layer().querySelector('g')).toBeNull();
    touch(layer(), 'touchend', []);
    pointer(layer(), 'pointerup', 200, 200, 2);
    pointer(layer(), 'pointerup', 100, 250, 1);
    expect(strokes).toHaveLength(0);
    // After lifting, one finger draws again
    pointer(layer(), 'pointerdown', 50, 50, 3);
    pointer(layer(), 'pointerup', 60, 60, 3);
    expect(strokes).toHaveLength(1);
    laser.destroy();
  });

  it('trackpad and wheel scrolling reach the page under the laser while it is on', () => {
    const { scrollBy } = scrollBox();
    const laser = installReviewLaser(window);
    laser.set(true);
    const wheel = new WheelEvent('wheel', { deltaY: 120, clientX: 100, clientY: 100, bubbles: true, cancelable: true });
    layer().dispatchEvent(wheel);
    expect(wheel.defaultPrevented).toBe(true);
    expect(scrollBy).toHaveBeenCalledWith(0, 120);
    laser.destroy();
  });

  it('two fingers on a streamed screen only cancel the stroke: there is no page under it to scroll', () => {
    const { scrollBy } = scrollBox();
    const host = document.createElement('div');
    document.body.append(host);
    const laser = installReviewLaser(window, { host });
    laser.set(true);
    pointer(layer(), 'pointerdown', 10, 10, 1);
    touch(layer(), 'touchstart', [[10, 10], [30, 10]]);
    touch(layer(), 'touchmove', [[10, 0], [30, 0]]);
    expect(layer().querySelector('g')).toBeNull();
    expect(scrollBy).not.toHaveBeenCalled();
    laser.destroy();
  });
  it('a stroke already drawn when the second finger lands is kept, not thrown away', () => {
    const strokes: LaserStroke[] = [];
    scrollBox();
    const laser = installReviewLaser(window, { onStroke: (stroke) => strokes.push(stroke) });
    laser.set(true);
    pointer(layer(), 'pointerdown', 100, 100, 1);
    pointer(layer(), 'pointermove', 100, 200, 1);
    touch(layer(), 'touchstart', [[100, 200], [200, 200]]);
    expect(strokes).toHaveLength(1);
    expect(strokes[0].points).toEqual([[0.25, 0.125], [0.25, 0.25]]);
    laser.destroy();
  });

  it('lines still on screen fade right away once two fingers actually scroll, so they do not point at the wrong thing', () => {
    scrollBox();
    const laser = installReviewLaser(window);
    laser.set(true);
    pointer(layer(), 'pointerdown', 100, 100, 1);
    pointer(layer(), 'pointermove', 100, 200, 1);
    pointer(layer(), 'pointerup', 100, 200, 1);
    const group = layer().querySelector('g')!;
    expect(group.style.opacity).not.toBe('0');
    // A second finger landed but has not scrolled yet: the line stays
    touch(layer(), 'touchstart', [[150, 300], [250, 300]]);
    expect(group.style.opacity).not.toBe('0');
    touch(layer(), 'touchmove', [[150, 260], [250, 260]]);
    expect(group.style.transition).toContain('120ms');
    expect(group.style.opacity).toBe('0');
    laser.destroy();
  });

  it('over a draft that zooms itself, two fingers and the wheel go to the draft instead of scrolling, and lines fade once the fingers move', () => {
    const { scrollBy } = scrollBox();
    const host = document.createElement('div');
    document.body.append(host);
    const pinch = vi.fn(), wheel = vi.fn(() => true);
    const strokes: LaserStroke[] = [];
    const laser = installReviewLaser(window, { host, zoom: { pinch, wheel }, onStroke: (stroke) => strokes.push(stroke) });
    laser.set(true);
    pointer(layer(), 'pointerdown', 100, 100, 1);
    pointer(layer(), 'pointermove', 100, 200, 1);
    pointer(layer(), 'pointerup', 100, 200, 1);
    const group = layer().querySelector('g')!;
    touch(layer(), 'touchstart', [[150, 300], [250, 300]]);
    expect(pinch).toHaveBeenLastCalledWith('start', { x: 200, y: 300 }, 100);
    expect(group.style.opacity).not.toBe('0');
    touch(layer(), 'touchmove', [[100, 300], [300, 300]]);
    expect(pinch).toHaveBeenLastCalledWith('move', { x: 200, y: 300 }, 200);
    expect(group.style.transition).toContain('120ms');
    expect(scrollBy).not.toHaveBeenCalled();
    // A late pointerdown from the second finger does not start a new stroke
    pointer(layer(), 'pointerdown', 300, 300, 2);
    expect(layer().querySelectorAll('g')).toHaveLength(1);
    touch(layer(), 'touchend', [[100, 300]]);
    expect(pinch).toHaveBeenLastCalledWith('end', { x: 200, y: 300 }, 100);
    expect(strokes).toHaveLength(1);
    const scroll = new WheelEvent('wheel', { deltaY: -120, ctrlKey: true, clientX: 100, clientY: 100, bubbles: true, cancelable: true });
    layer().dispatchEvent(scroll);
    expect(scroll.defaultPrevented).toBe(true);
    expect(wheel).toHaveBeenCalledWith(scroll);
    expect(scrollBy).not.toHaveBeenCalled();
    laser.destroy();
  });

  it('a laser over a part of the screen scrolls only what scrolls inside that part', () => {
    const host = document.createElement('div');
    document.body.append(host);
    const { box, scrollBy } = scrollBox();
    host.append(box);
    const laser = installReviewLaser(window, { host });
    laser.set(true);
    touch(layer(), 'touchstart', [[10, 100], [30, 100]]);
    touch(layer(), 'touchmove', [[10, 60], [30, 60]]);
    expect(scrollBy).toHaveBeenLastCalledWith(0, 40);
    laser.destroy();
  });

  it('tells the recording bar whether two fingers can scroll under the laser that is on', () => {
    expect(laserScrolls()).toBe(true);
    const page = installReviewLaser(window);
    page.set(true);
    expect(laserScrolls()).toBe(true);
    page.destroy();
    const stream = installReviewLaser(window, { host: document.body });
    stream.set(true);
    expect(laserScrolls()).toBe(false);
    stream.set(false);
    expect(laserScrolls()).toBe(true);
    stream.destroy();
  });
});
