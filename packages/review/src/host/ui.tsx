import { forwardRef, type ReactNode } from 'react';
import { reviewHost } from './index';

// The review components draw these; each one is whatever the host app configured (its own design
// system) or the plain default in ../ui.

const pass = (name: 'Button' | 'Input' | 'Dialog' | 'DialogContent' | 'DialogDescription' | 'DialogFooter' | 'DialogHeader' | 'DialogTitle') =>
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  forwardRef<any, any>(function HostComponent(props, ref) {
    const Component = reviewHost().ui[name];
    return <Component ref={ref} {...props} />;
  });

export const Button = pass('Button');
export const Input = pass('Input');
export const Dialog = pass('Dialog');
export const DialogContent = pass('DialogContent');
export const DialogDescription = pass('DialogDescription');
export const DialogFooter = pass('DialogFooter');
export const DialogHeader = pass('DialogHeader');
export const DialogTitle = pass('DialogTitle');

export function FloatingPortal({ children }: { children: ReactNode }) {
  const Portal = reviewHost().ui.FloatingPortal;
  return <Portal>{children}</Portal>;
}

export function renderIcon(name: string, props?: { className?: string; [prop: string]: unknown }): ReactNode {
  return reviewHost().ui.renderIcon(name, props);
}

export function cn(...classes: unknown[]): string {
  return reviewHost().ui.cn(...classes);
}
