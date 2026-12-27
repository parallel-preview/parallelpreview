import type { ComponentProps, CSSProperties } from 'react';

// The frame a draft page fills the screen with: the phone's status bar height is given up here, so the title bar, the draft canvas and
// the comment panel that covers the whole canvas all start below the status bar.
export function DesignScreen({ className = '', children, ...rest }: ComponentProps<'div'>) {
  return <div className={`flex min-h-0 flex-col bg-card ${className}`} style={{ paddingTop: 'var(--app-inset-top, 0px)' }} {...rest}>
    <div className="flex min-h-0 flex-1 flex-col bg-background" style={{ '--app-inset-top': '0px' } as CSSProperties}>{children}</div>
  </div>;
}
