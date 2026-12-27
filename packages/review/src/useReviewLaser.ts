import { useCallback, useEffect, useRef, useState } from 'react';
import { installReviewLaser, type LaserController, type LaserOptions, type LaserPoint, type LaserShape } from './laser';

// One laser pointer stroke in a recording's event log (the same shape as pageLaser in product pages: kind laser,
// positions 0-1). at is the release time; shape is circle, line or dot; targets are the elements with text that were
// pointed at (LaserStroke.targets in laser.ts, as described by `describe`; a host app can supply component names,
// selectors and their text so the AI can find the code); target is the first of them.
export interface LaserEvent { kind: 'laser'; at: number; durationMs: number; points: LaserPoint[]; shape?: LaserShape; target?: unknown; targets?: unknown[] }

// Installs a laser pointer on this page (laser.ts), mounted and removed with the component.
// paint: draws onto every recorded frame (streamed screens); drain: takes the accumulated events (the recorder
// collects them once a second). zoom: when laid over a view that zooms itself (viewing a draft), pinch and wheel
// are handed to it (LaserOptions.zoom in laser.ts).
export function useReviewLaser({ host, zIndex, describe, zoom }: { host?: LaserOptions['host']; zIndex?: string; describe?: (target: Element) => unknown; zoom?: LaserOptions['zoom'] } = {}) {
  const [on, setOn] = useState(false);
  const controller = useRef<LaserController | null>(null);
  const events = useRef<LaserEvent[]>([]);
  const latest = useRef({ host, describe, zoom });
  latest.current = { host, describe, zoom };
  useEffect(() => {
    const laser = installReviewLaser(window, {
      host: latest.current.host ? () => { const value = latest.current.host; return typeof value === 'function' ? value() : value || null; } : undefined,
      zoom: latest.current.zoom ? {
        pinch: (phase, center, distance) => latest.current.zoom?.pinch(phase, center, distance),
        wheel: (event) => !!latest.current.zoom?.wheel(event),
      } : undefined,
      zIndex,
      onStroke: (stroke) => {
        if (events.current.length >= 500) events.current.shift();
        const describe = (el: Element | null) => {
          try { return el && latest.current.describe ? latest.current.describe(el) : undefined; } catch { return undefined; }
        };
        const target = describe(stroke.target);
        const targets = stroke.targets.map(describe).filter((value) => value !== undefined);
        events.current.push({ kind: 'laser', at: stroke.endedAt, durationMs: stroke.endedAt - stroke.at,
          points: stroke.points.slice(0, 64).map((p) => [Math.round(p[0] * 1000) / 1000, Math.round(p[1] * 1000) / 1000] as LaserPoint),
          shape: stroke.shape, ...(target ? { target } : {}), ...(targets.length ? { targets } : {}) });
      },
    });
    controller.current = laser;
    return () => { laser.destroy(); controller.current = null; };
  }, [zIndex]);
  const set = useCallback((next: boolean) => { controller.current?.set(next); setOn(next); }, []);
  const toggle = useCallback(() => set(!controller.current?.isOn()), [set]);
  const paint = useCallback((ctx: CanvasRenderingContext2D, width: number, height: number) => controller.current?.paint(ctx, width, height), []);
  const drain = useCallback(() => events.current.splice(0), []);
  return { on, set, toggle, paint, drain };
}
