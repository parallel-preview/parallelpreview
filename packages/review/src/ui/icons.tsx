import type { ReactNode } from 'react';

// Outline icons the review draws (24-unit grid, 1.5 stroke, currentColor). Paths follow Lucide (ISC license).
const PATHS: Record<string, string[]> = {
  'loader-circle': ['M21 12a9 9 0 1 1-6.219-8.56'],
  mic: ['M12 19v3', 'M19 10v2a7 7 0 0 1-14 0v-2', 'M9 5a3 3 0 0 1 6 0v7a3 3 0 0 1-6 0Z'],
  'chevron-left': ['m15 18-6-6 6-6'],
  'chevron-right': ['m9 18 6-6-6-6'],
  close: ['M18 6 6 18', 'm6 6 12 12'],
  undo: ['M9 14 4 9l5-5', 'M4 9h10.5a5.5 5.5 0 0 1 5.5 5.5a5.5 5.5 0 0 1-5.5 5.5H11'],
  redo: ['m15 14 5-5-5-5', 'M20 9H9.5A5.5 5.5 0 0 0 4 14.5A5.5 5.5 0 0 0 9.5 20H13'],
  'eraser-outline': ['m7 21-4.3-4.3c-1-1-1-2.5 0-3.4l9.6-9.6c1-1 2.5-1 3.4 0l5.6 5.6c1 1 1 2.5 0 3.4L13 21', 'M22 21H7', 'm5 11 9 9'],
  trash: ['M3 6h18', 'M19 6v14c0 1-1 2-2 2H7c-1 0-2-1-2-2V6', 'M8 6V4c0-1 1-2 2-2h4c1 0 2 1 2 2v2'],
  text: ['M4 7V4h16v3', 'M9 20h6', 'M12 4v16'],
};

export function renderDefaultIcon(name: string, props?: { className?: string; [prop: string]: unknown }): ReactNode {
  const paths = PATHS[name];
  if (!paths) return null;
  const { className, ...rest } = props || {};
  return <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth={1.5} strokeLinecap="round" strokeLinejoin="round"
    aria-hidden="true" className={className || 'size-5'} {...(rest as object)}>
    {paths.map((d) => <path key={d} d={d} />)}
  </svg>;
}
