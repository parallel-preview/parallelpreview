import type { ComponentProps } from 'react';

// One loader for media preparation, uploads and downloads, and AI processing; the status text comes from the parent, and where the parent has none (the one on a tab) it sets its own role and aria-label.
// No border-current (the border already defaults to the text color): each plugin builds its own utilities, and if a later-loaded plugin also uses border-current,
// that full-ring color rule lands after border-r-transparent and fills in the gap, so the spin is invisible and it looks like a static circle.
export function LoadingSpinner({ className = 'size-4', ...props }: ComponentProps<'span'>) {
  return <span aria-hidden={props['aria-label'] ? undefined : true} {...props} className={`inline-block shrink-0 animate-spin rounded-full border-2 border-r-transparent ${className}`} />;
}
