// Laser pointer: point things out to the AI on screen while recording. When on, one finger (mouse) does not operate the
// screen, it only draws; two fingers (trackpad, wheel) still scroll the screen beneath (over a draft they zoom and pan, see
// LaserOptions.zoom). The screen keeps running, and a line fades by itself shortly after it stops.
// The same code is used in three places:
//   1. An app that embeds these screens calls installReviewLaser directly on its own page.
//   2. The browser "use it" view: review-capture.js on the product page calls pageLaser (toggled via postMessage).
//   3. Native product pages in the app: REVIEW_LASER (the source of these two functions) is injected and toggled.
// Lines are drawn on the page's own SVG, so rrweb records them (they show in the rendered replay), screenshots include them,
// and native page screen recordings capture them too.
// Over phone and desktop stream screens (ScreenReview) the layer covers the screen element (host), and paint draws the
// lines onto each recorded frame.
//
// installReviewLaser and pageLaser are injected into other pages via toString: they must not use anything from outside the
// function (imports, module variables, helpers).

export type LaserPoint = [number, number];
// Whether a stroke is a circle, a line or a dot
export type LaserShape = 'circle' | 'line' | 'dot';
export interface LaserStroke {
  // When drawing started and ended (epoch ms)
  at: number;
  endedAt: number;
  // Positions relative to the covered area (0-1, top left 0,0)
  points: LaserPoint[];
  shape: LaserShape;
  // Elements pointed at: for a circle, those inside it (if none is fully inside, those it overlaps, most overlap first);
  // for a line, those it crosses. Only the most specific elements with text are kept (circles in screen order, lines in
  // drawing order, at most 4)
  targets: Element[];
  // The first of targets; if no element with text was hit, the element under the stroke's centre (null if none)
  target: Element | null;
}
export interface LaserOptions {
  // Cover this element (the stream screen; pass a function if the element gets replaced, so it is looked up each time);
  // without it the whole window is covered
  host?: HTMLElement | (() => HTMLElement | null) | null;
  onStroke?: (stroke: LaserStroke) => void;
  // Stacking level; defaults to the top (the recording bar must sit above it to stay clickable)
  zIndex?: string;
  // Over a screen that zooms itself (draft viewing): two fingers do not scroll beneath but go to pinch for zoom and pan
  // (start when two fingers land, move as they move, end when fewer than two remain; center is the midpoint and distance
  // the spread, in window coordinates). Wheel and trackpad go to wheel, which returns true if the view changed.
  zoom?: {
    pinch: (phase: 'start' | 'move' | 'end', center: { x: number; y: number }, distance: number) => void;
    wheel: (event: WheelEvent) => boolean;
  };
}
export interface LaserController {
  set: (on: boolean) => void;
  isOn: () => boolean;
  // Draw the lines still visible onto this recorded frame (width and height are the frame size, matching the covered area)
  paint: (ctx: CanvasRenderingContext2D, width: number, height: number) => void;
  destroy: () => void;
}

export const LASER_HOLD_MS = 1200;
export const LASER_FADE_MS = 800;

export function installReviewLaser(win: Window, options?: LaserOptions): LaserController {
  const HOLD = 1200, FADE = 800, RGB = '255,45,45', CORE = 4, GLOW = 12;
  const opts = options || {};
  const doc = win.document;
  const SVG_NS = 'http://www.w3.org/2000/svg';
  type Live = { at: number; endedAt: number; points: LaserPoint[]; group: SVGGElement; core: SVGPathElement; glow: SVGPathElement };
  const strokes: Live[] = [];
  let on = false;
  let current: Live | null = null;
  let pointer: number | null = null;
  // Two-finger scroll in progress: the last midpoint (for zoom, the midpoint and spread when the fingers landed), the element
  // to scroll, and whether the lines on screen were cleared (only once it really scrolls)
  let pan: { x: number; y: number; spread: number; target: Element | null; cleared: boolean } | null = null;
  let rect = { left: 0, top: 0, width: win.innerWidth || 1, height: win.innerHeight || 1 };

  const layer = doc.createElement('div');
  layer.setAttribute('data-review-laser', '');
  // Covering one screen element (stream screen, draft): the recording bar's hint uses this to say whether the laser must be
  // turned off to scroll (laserScrolls)
  if (opts.host) layer.setAttribute('data-host', '');
  layer.setAttribute('aria-hidden', 'true');
  layer.style.cssText = 'position:fixed;left:0;top:0;width:100vw;height:100vh;pointer-events:none;touch-action:none;user-select:none;-webkit-user-select:none;cursor:crosshair;contain:strict;background:transparent;';
  layer.style.zIndex = opts.zIndex || '2147483646';
  const svg = doc.createElementNS(SVG_NS, 'svg') as SVGSVGElement;
  svg.setAttribute('viewBox', '0 0 1000 1000');
  svg.setAttribute('preserveAspectRatio', 'none');
  svg.setAttribute('style', 'position:absolute;left:0;top:0;width:100%;height:100%;overflow:visible;pointer-events:none;');
  layer.appendChild(svg);

  const hostOf = (): HTMLElement | null => (typeof opts.host === 'function' ? opts.host() : opts.host) || null;
  const place = () => {
    const host = hostOf();
    if (opts.host) {
      if (!host) return;
      const box = host.getBoundingClientRect();
      rect = { left: box.left, top: box.top, width: box.width || 1, height: box.height || 1 };
      layer.style.left = box.left + 'px'; layer.style.top = box.top + 'px';
      layer.style.width = box.width + 'px'; layer.style.height = box.height + 'px';
    } else rect = { left: 0, top: 0, width: win.innerWidth || 1, height: win.innerHeight || 1 };
  };
  const fixedHost = opts.host && typeof opts.host !== 'function' ? opts.host : null;
  const observer = fixedHost && typeof ResizeObserver !== 'undefined' ? new ResizeObserver(place) : null;
  if (observer && fixedHost) observer.observe(fixedHost);
  win.addEventListener('resize', place);
  win.addEventListener('scroll', place, true);
  place();
  (doc.body || doc.documentElement).appendChild(layer);

  const pathOf = (points: LaserPoint[]) => {
    const list = points.length === 1 ? [points[0], points[0]] : points;
    return list.map((p, i) => (i ? 'L' : 'M') + Math.round(p[0] * 10000) / 10 + ' ' + Math.round(p[1] * 10000) / 10).join(' ');
  };
  const makePath = (color: string, width: number) => {
    const path = doc.createElementNS(SVG_NS, 'path') as SVGPathElement;
    path.setAttribute('fill', 'none');
    path.setAttribute('stroke', color);
    path.setAttribute('stroke-width', String(width));
    path.setAttribute('stroke-linecap', 'round');
    path.setAttribute('stroke-linejoin', 'round');
    path.setAttribute('vector-effect', 'non-scaling-stroke');
    return path;
  };
  const toPoint = (event: PointerEvent): LaserPoint => [
    Math.min(1, Math.max(0, (event.clientX - rect.left) / rect.width)),
    Math.min(1, Math.max(0, (event.clientY - rect.top) / rect.height)),
  ];
  // Which elements a stroke points at (shape, targets, target of LaserStroke). Found by layout position rather than hit
  // testing: on some screens (diagram canvases) nodes ignore the pointer, and elementFromPoint only returns the canvas.
  // Circle: elements with text whose centre is inside the circle and most of which lies in its bounding box, in screen
  // order. If there are none (the circle is smaller than the element, e.g. only a corner of a tilted stamp), take elements
  // with text overlapping the bounding box, largest overlap first (at least a tenth). Line and dot: elements with text the
  // line crosses (within 10px above or below, so underlines and strike-throughs count), in drawing order. "With text" means
  // its own text (not its children's) or aria-label, title, alt, placeholder, so the result is the most specific element,
  // not a container's whole text. Elements covered by another layer do not count (their centre hits an unrelated element),
  // nor do the recording bar and the laser layer.
  const pointTargets = (points: LaserPoint[]): { shape: LaserShape; targets: Element[]; target: Element | null } => {
    const px = points.map((p) => [rect.left + p[0] * rect.width, rect.top + p[1] * rect.height]);
    let minX = Infinity, minY = Infinity, maxX = -Infinity, maxY = -Infinity, length = 0, cx = 0, cy = 0;
    px.forEach(([x, y], i) => {
      minX = Math.min(minX, x); minY = Math.min(minY, y); maxX = Math.max(maxX, x); maxY = Math.max(maxY, y);
      cx += x / px.length; cy += y / px.length;
      if (i) length += Math.hypot(x - px[i - 1][0], y - px[i - 1][1]);
    });
    const w = maxX - minX, h = maxY - minY, size = Math.max(w, h);
    const gap = Math.hypot(px[px.length - 1][0] - px[0][0], px[px.length - 1][1] - px[0][1]);
    // Circle: goes around (length at least 2.2x the larger side), ends near its start (gap under three quarters), and has
    // some width and height
    const shape: LaserShape = size < 12 ? 'dot' : Math.min(w, h) >= 12 && length >= 2.2 * size && gap <= 0.75 * size ? 'circle' : 'line';
    const NEAR = 10;
    const ownText = (el: Element) => {
      let text = '';
      for (const node of Array.from(el.childNodes)) if (node.nodeType === 3) text += node.nodeValue || '';
      text = text.replace(/\s+/g, ' ').trim();
      return text || ['aria-label', 'title', 'alt', 'placeholder'].map((name) => (el.getAttribute(name) || '').trim()).find(Boolean) || '';
    };
    const usable = (el: Element | null): el is Element => !!el && el !== doc.documentElement && el !== doc.body && !el.closest('[data-review-chrome],[data-review-laser]');
    const inside = (x: number, y: number) => {
      let hit = false;
      for (let i = 0, j = px.length - 1; i < px.length; j = i++) {
        const [xi, yi] = px[i], [xj, yj] = px[j];
        if ((yi > y) !== (yj > y) && x < ((xj - xi) * (y - yi)) / (yj - yi) + xi) hit = !hit;
      }
      return hit;
    };
    // A sample point every 6px along the line
    const samples: number[][] = [];
    px.forEach(([x, y], i) => {
      const [fx, fy] = i ? px[i - 1] : [x, y];
      const n = Math.max(1, Math.ceil(Math.hypot(x - fx, y - fy) / 6));
      for (let k = i ? 1 : 0; k <= n; k++) samples.push([fx + ((x - fx) * k) / n, fy + ((y - fy) * k) / n]);
    });
    const before = layer.style.pointerEvents;
    layer.style.pointerEvents = 'none';
    const found: Array<{ el: Element; order: number }> = [];
    // Elements the circle only partly covers: order is the overlap with its bounding box (negative, larger first)
    const partly: Array<{ el: Element; order: number }> = [];
    let center: Element | null = null;
    try {
      const all = doc.body ? doc.body.getElementsByTagName('*') : [];
      for (let i = 0; i < all.length && i < 40000; i++) {
        const el = all[i];
        if (!ownText(el)) continue;
        const box = el.getBoundingClientRect();
        if (box.width <= 0 || box.height <= 0 || box.right < minX - NEAR || box.left > maxX + NEAR || box.bottom < minY - NEAR || box.top > maxY + NEAR) continue;
        let order = -1, list = found;
        if (shape === 'circle') {
          const overlap = Math.max(0, Math.min(box.right, maxX) - Math.max(box.left, minX)) * Math.max(0, Math.min(box.bottom, maxY) - Math.max(box.top, minY));
          if (inside(box.left + box.width / 2, box.top + box.height / 2) && overlap >= 0.6 * box.width * box.height) order = 0;
          else if (overlap >= 0.1 * w * h) { order = -overlap; list = partly; }
        } else if (box.width * box.height <= 0.25 * rect.width * rect.height) {
          order = samples.findIndex(([x, y]) => x >= box.left - 2 && x <= box.right + 2 && y >= box.top - NEAR && y <= box.bottom + NEAR);
        }
        if ((list === found && order < 0) || !usable(el)) continue;
        const visible = (el as Element & { checkVisibility?: (o?: object) => boolean }).checkVisibility;
        if (visible && !visible.call(el, { opacityProperty: true, visibilityProperty: true })) continue;
        const hit = doc.elementFromPoint(box.left + box.width / 2, box.top + box.height / 2);
        if (hit && hit !== el && !el.contains(hit) && !hit.contains(el)) continue;
        list.push({ el, order });
      }
      center = doc.elementFromPoint(cx, cy);
    } catch { /* record the stroke even without elements */ }
    layer.style.pointerEvents = before;
    // Circles in screen order (the scan order), partial overlaps by overlap area, lines in drawing order
    const picked = found.length ? found : partly;
    picked.sort((a, b) => a.order - b.order);
    // An element inside another element that was also hit (a count badge in a tab) is part of it, so only the outer one is
    // kept: its recorded text is all its visible text, which already includes the inner one
    const targets: Element[] = [], texts: string[] = [];
    for (const { el } of picked) {
      const text = ownText(el);
      if (texts.includes(text) || picked.some((other) => other.el !== el && other.el.contains(el))) continue;
      texts.push(text); targets.push(el);
      if (targets.length === 4) break;
    }
    return { shape, targets, target: targets[0] || (usable(center) ? center : null) };
  };

  // Change opacity only after HOLD: rrweb records the moment opacity changes, so the replay also holds for HOLD and then
  // fades. (If adding the line and changing opacity land in the same replay frame, the transition does not run and the
  // line vanishes on release, hence waiting until HOLD.)
  const fadeOut = (stroke: Live) => {
    win.setTimeout(() => {
      stroke.group.style.transition = 'opacity ' + FADE + 'ms linear';
      stroke.group.style.opacity = '0';
    }, HOLD);
    win.setTimeout(() => {
      stroke.group.remove();
      const index = strokes.indexOf(stroke);
      if (index >= 0) strokes.splice(index, 1);
    }, HOLD + FADE + 80);
  };
  const end = () => {
    const stroke = current;
    current = null; pointer = null;
    if (!stroke) return;
    stroke.endedAt = Date.now();
    fadeOut(stroke);
    if (opts.onStroke) {
      try { opts.onStroke({ at: stroke.at, endedAt: stroke.endedAt, points: stroke.points.slice(), ...pointTargets(stroke.points) }); } catch { /* a failing callback must not stop drawing */ }
    }
  };
  const down = (event: PointerEvent) => {
    if (!on || pointer !== null || pan || (event.pointerType === 'mouse' && event.button !== 0)) return;
    event.preventDefault(); event.stopPropagation();
    place();
    pointer = event.pointerId;
    try { layer.setPointerCapture(event.pointerId); } catch { /* drawing works without pointer capture */ }
    const group = doc.createElementNS(SVG_NS, 'g') as SVGGElement;
    const glow = makePath('rgba(' + RGB + ',0.35)', GLOW), core = makePath('rgb(' + RGB + ')', CORE);
    group.appendChild(glow); group.appendChild(core);
    svg.appendChild(group);
    current = { at: Date.now(), endedAt: 0, points: [toPoint(event)], group, core, glow };
    strokes.push(current);
    const d = pathOf(current.points);
    core.setAttribute('d', d); glow.setAttribute('d', d);
  };
  const move = (event: PointerEvent) => {
    if (!current || event.pointerId !== pointer) return;
    event.preventDefault(); event.stopPropagation();
    const next = toPoint(event), last = current.points[current.points.length - 1];
    // Skip moves under 2px: the line looks just as smooth and the replay log is much smaller
    if (Math.hypot((next[0] - last[0]) * rect.width, (next[1] - last[1]) * rect.height) < 2) return;
    current.points.push(next);
    const d = pathOf(current.points);
    current.core.setAttribute('d', d); current.glow.setAttribute('d', d);
  };
  const up = (event: PointerEvent) => {
    if (event.pointerId !== pointer) return;
    event.preventDefault(); event.stopPropagation();
    end();
  };
  // Two fingers scroll the screen beneath (as when circling a screenshot: one finger draws, two move), so scrolling still
  // works with the laser on; otherwise every swipe draws a line and there is no obvious way to scroll.
  // When a second finger lands, a stroke that just began (under 0.25s and under 24px) is dropped; a longer one is kept.
  const strokePx = (stroke: Live) => {
    let length = 0;
    for (let i = 1; i < stroke.points.length; i++) {
      const a = stroke.points[i - 1], b = stroke.points[i];
      length += Math.hypot((b[0] - a[0]) * rect.width, (b[1] - a[1]) * rect.height);
    }
    return length;
  };
  const dropOrKeep = () => {
    const stroke = current;
    if (!stroke) return;
    if (Date.now() - stroke.at >= 250 || strokePx(stroke) >= 24) { end(); return; }
    current = null; pointer = null;
    stroke.group.remove();
    const index = strokes.indexOf(stroke);
    if (index >= 0) strokes.splice(index, 1);
  };
  // Once the screen scrolls, lines still on screen point at the wrong place: fade them now (and stop painting them into
  // recorded frames)
  const clearLines = () => {
    const gone = Date.now() - HOLD - FADE;
    for (const stroke of strokes) {
      if (stroke === current) continue;
      stroke.endedAt = Math.min(stroke.endedAt || gone, gone);
      stroke.group.style.transition = 'opacity 120ms linear';
      stroke.group.style.opacity = '0';
    }
  };
  // The nearest scrollable element under the fingers. When covering one screen element (host), only scroll inside it: a
  // stream screen has no scrollable page beneath, so nothing scrolls.
  const scrollerAt = (x: number, y: number): Element | null => {
    const host = opts.host ? hostOf() : null;
    const before = layer.style.pointerEvents;
    layer.style.pointerEvents = 'none';
    let el: Element | null = null;
    try { el = doc.elementFromPoint(x, y); } catch { el = null; }
    layer.style.pointerEvents = before;
    for (; el && el !== doc.body && el !== doc.documentElement; el = el.parentElement) {
      if (host && !host.contains(el)) break;
      const style = win.getComputedStyle(el);
      if ((/(auto|scroll|overlay)/.test(style.overflowY) && el.scrollHeight > el.clientHeight + 1)
        || (/(auto|scroll|overlay)/.test(style.overflowX) && el.scrollWidth > el.clientWidth + 1)) return el;
    }
    return opts.host ? null : doc.scrollingElement || doc.documentElement;
  };
  const centerOf = (touches: TouchList) => {
    let x = 0, y = 0;
    for (let i = 0; i < touches.length; i++) { x += touches[i].clientX / touches.length; y += touches[i].clientY / touches.length; }
    return { x, y };
  };
  const spreadOf = (touches: TouchList) => touches.length < 2 ? 0 : Math.hypot(touches[0].clientX - touches[1].clientX, touches[0].clientY - touches[1].clientY);
  const touchStart = (event: TouchEvent) => {
    if (!on) return;
    event.preventDefault(); event.stopPropagation();
    if (event.touches.length < 2) return;
    dropOrKeep();
    const center = centerOf(event.touches), spread = spreadOf(event.touches);
    pan = { x: center.x, y: center.y, spread, target: opts.zoom ? null : scrollerAt(center.x, center.y), cleared: false };
    if (opts.zoom) opts.zoom.pinch('start', center, spread);
  };
  const touchMove = (event: TouchEvent) => {
    if (!on) return;
    event.preventDefault(); event.stopPropagation();
    if (!pan || event.touches.length < 2) return;
    const center = centerOf(event.touches);
    if (opts.zoom) {
      const spread = spreadOf(event.touches);
      // Clear the lines only once the fingers really moved or spread since they landed
      if (!pan.cleared && (Math.hypot(pan.x - center.x, pan.y - center.y) > 2 || Math.abs(pan.spread - spread) > 2)) { clearLines(); pan.cleared = true; }
      opts.zoom.pinch('move', center, spread);
      return;
    }
    if (pan.target) {
      if (!pan.cleared && Math.hypot(pan.x - center.x, pan.y - center.y) > 2) { clearLines(); pan.cleared = true; }
      pan.target.scrollBy(pan.x - center.x, pan.y - center.y);
    }
    pan.x = center.x; pan.y = center.y;
  };
  // Fewer than two fingers: this two-finger gesture ends (the zoom end is only a notification, with the landing position)
  const endPan = () => {
    if (pan && opts.zoom) opts.zoom.pinch('end', { x: pan.x, y: pan.y }, pan.spread);
    pan = null;
  };
  const touchEnd = (event: TouchEvent) => { if (event.touches.length < 2) endPan(); };
  // Trackpad two-finger and mouse wheel: still scroll the screen beneath the laser (over a draft, zoom and pan instead)
  const wheel = (event: WheelEvent) => {
    if (!on) return;
    if (opts.zoom) {
      event.preventDefault();
      if (opts.zoom.wheel(event)) clearLines();
      return;
    }
    const target = scrollerAt(event.clientX, event.clientY);
    if (!target) return;
    event.preventDefault();
    clearLines();
    const unit = event.deltaMode === 1 ? 16 : event.deltaMode === 2 ? rect.height : 1;
    target.scrollBy(event.deltaX * unit, event.deltaY * unit);
  };
  // When on, swallow all clicks and touches so they do not reach the screen beneath (two-finger scrolling is done above)
  const swallow = (event: Event) => { if (on) { event.preventDefault(); event.stopPropagation(); } };
  layer.addEventListener('pointerdown', down);
  layer.addEventListener('pointermove', move);
  layer.addEventListener('pointerup', up);
  layer.addEventListener('pointercancel', up);
  layer.addEventListener('click', swallow);
  layer.addEventListener('contextmenu', swallow);
  layer.addEventListener('touchstart', touchStart, { passive: false });
  layer.addEventListener('touchmove', touchMove, { passive: false });
  layer.addEventListener('touchend', touchEnd);
  layer.addEventListener('touchcancel', touchEnd);
  layer.addEventListener('wheel', wheel, { passive: false });

  return {
    set: (next: boolean) => {
      if (on === next) return;
      on = next;
      if (!on) { end(); endPan(); }
      place();
      layer.style.pointerEvents = on ? 'auto' : 'none';
      layer.setAttribute('data-on', on ? '1' : '0');
    },
    isOn: () => on,
    paint: (ctx: CanvasRenderingContext2D, width: number, height: number) => {
      const now = Date.now();
      const scale = width / rect.width;
      for (const stroke of strokes) {
        const alpha = stroke.endedAt ? Math.min(1, Math.max(0, 1 - (now - stroke.endedAt - HOLD) / FADE)) : 1;
        if (alpha <= 0 || !stroke.points.length) continue;
        const list = stroke.points.length === 1 ? [stroke.points[0], stroke.points[0]] : stroke.points;
        for (const [color, line] of [['rgba(' + RGB + ',' + 0.35 * alpha + ')', GLOW], ['rgba(' + RGB + ',' + alpha + ')', CORE]] as const) {
          ctx.save();
          ctx.strokeStyle = color; ctx.lineWidth = line * scale; ctx.lineCap = 'round'; ctx.lineJoin = 'round';
          ctx.beginPath();
          list.forEach((p, i) => { if (i) ctx.lineTo(p[0] * width, p[1] * height); else ctx.moveTo(p[0] * width, p[1] * height); });
          ctx.stroke();
          ctx.restore();
        }
      }
    },
    destroy: () => {
      on = false; current = null; pointer = null; pan = null;
      observer?.disconnect();
      win.removeEventListener('resize', place);
      win.removeEventListener('scroll', place, true);
      layer.remove();
      strokes.length = 0;
    },
  };
}

// For the recording bar's hint: whether the active laser on this page lets two fingers scroll. Over a stream screen it
// cannot (turn it off first). When the laser lives inside the product page (native product page, iframe) this page has
// no such layer; those are web pages and do scroll.
export function laserScrolls(doc: Document = document): boolean {
  const layer = doc.querySelector('[data-review-laser][data-on="1"]');
  return !layer || !layer.hasAttribute('data-host');
}

// The laser inside a product page (iframe, native WebView): toggled with window.__psbxReviewLaser(on); each stroke goes
// into the activity log (__psbxReviewAdd from REVIEW_TELEMETRY).
// targets are the elements with text that were circled or crossed, target the first of them (or the element under the
// stroke's centre if none had text). Each is recorded as a label (tag#id.class, only the first two plain class names)
// plus its text, in the same format as the host app's log. Returns true once installed (a page is only set up once).
export function pageLaser(win: Window, install: typeof installReviewLaser): boolean {
  const w = win as Window & { __psbxReviewLaser?: (on: boolean) => void; __psbxReviewAdd?: (event: Record<string, unknown>) => void };
  if (w.__psbxReviewLaser) return true;
  const label = (el: Element) => {
    const id = el.id && /^[a-zA-Z0-9_-]{1,64}$/.test(el.id) ? '#' + el.id : '';
    const classes = Array.from(el.classList || []).filter((name) => /^[a-zA-Z_][a-zA-Z0-9_-]{0,63}$/.test(name)).slice(0, 2);
    return el.tagName.toLowerCase() + id + classes.map((name) => '.' + name).join('');
  };
  const textOf = (el: Element) => (((el as HTMLElement).innerText || el.textContent || '').replace(/\s+/g, ' ').trim() || el.getAttribute('aria-label') || '').slice(0, 60);
  const describe = (el: Element) => ({ selector: label(el), text: textOf(el) });
  const laser = install(win, {
    onStroke: (stroke) => {
      if (!w.__psbxReviewAdd) return;
      const event: Record<string, unknown> = { kind: 'laser', durationMs: stroke.endedAt - stroke.at, shape: stroke.shape, targets: stroke.targets.map(describe),
        points: stroke.points.slice(0, 64).map((p) => [Math.round(p[0] * 1000) / 1000, Math.round(p[1] * 1000) / 1000]) };
      if (stroke.target && stroke.target.tagName) event.target = describe(stroke.target);
      w.__psbxReviewAdd(event);
    },
  });
  w.__psbxReviewLaser = (on: boolean) => laser.set(!!on);
  return true;
}

// The script injected into native product pages: installs, then switches on or off.
export function reviewLaserScript(on: boolean): string {
  // End with true: the native shell (WKWebView) treats an undefined result as an error
  return '(' + pageLaser.toString() + ')(window, ' + installReviewLaser.toString() + ');window.__psbxReviewLaser(' + (on ? 'true' : 'false') + ');true;';
}
