import { createPortal } from 'react-dom';
import type { ReactNode } from 'react';
import i18next, { type i18n as I18n } from 'i18next';
import { Button } from '../ui/button';
import { Input } from '../ui/input';
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '../ui/dialog';
import { renderDefaultIcon } from '../ui/icons';
import { cn } from '../ui/utils';
import type { ReviewHost } from './index';

// What the review uses when the app configured nothing: plain components, no speech pipeline,
// its own i18next instance in the browser's language.

function DefaultFloatingPortal({ children }: { children: ReactNode }) {
  return typeof document === 'undefined' ? null : createPortal(children, document.body);
}

const reloadGuards = new Map<() => string | null, string | undefined>();

/** Why a reload should wait right now (a review is recording), or null. Apps without their own guard registry call this before reloading. */
export function pendingReloadReason(): string | null {
  for (const guard of reloadGuards.keys()) {
    const reason = guard();
    if (reason) return reason;
  }
  return null;
}

let fallbackI18n: I18n | null = null;
function ownI18n(): I18n {
  if (fallbackI18n) return fallbackI18n;
  fallbackI18n = i18next.createInstance();
  const language = typeof navigator !== 'undefined' ? navigator.language : 'en';
  void fallbackI18n.init({ lng: language, fallbackLng: 'en', interpolation: { escapeValue: false }, resources: {} });
  return fallbackI18n;
}

let value: ReviewHost | null = null;
export function defaultReviewHost(): ReviewHost {
  if (value) return value;
  value = {
    ui: { Button, Input, Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle, renderIcon: renderDefaultIcon, FloatingPortal: DefaultFloatingPortal, cn: (...classes) => cn(...(classes as Parameters<typeof cn>)) },
    platform: {
      isNativeApp: false,
      registerReloadGuard: (guard, scope) => { reloadGuards.set(guard, scope); return () => { reloadGuards.delete(guard); }; },
      suppressFloatingButtons: () => () => {},
    },
    voice: null,
    get i18n() { return ownI18n(); },
  };
  return value;
}
