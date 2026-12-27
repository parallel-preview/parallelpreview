// useTranslation and I18nextProvider from the app's react-i18next (the shell's), so the screens and the
// app around them share one copy: a provider from one copy is invisible to the hooks of another.
import { createElement, type ComponentProps, type ReactElement } from 'react';
import type * as ReactI18next from 'react-i18next';
import { reactI18next } from '../shell';

export const useTranslation: typeof ReactI18next.useTranslation = ((...args: Parameters<typeof ReactI18next.useTranslation>) =>
  reactI18next.useTranslation(...args)) as typeof ReactI18next.useTranslation;

export function I18nextProvider(props: ComponentProps<typeof ReactI18next.I18nextProvider>): ReactElement {
  return createElement(reactI18next.I18nextProvider, props);
}
