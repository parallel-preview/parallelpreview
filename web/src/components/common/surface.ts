// Where a piece of UI is placed: page is the app's own settings and billing pages (ParallelPreview's cards); shell is inside the host shell's account (settings dialog), drawn in the shell's style.
export type Surface = 'page' | 'shell';

// Styles of the shell's settings dialog: global classes of the shell's settings dialog stylesheet, the ones its preferences use
// (sections with small headings and descriptions, single-choice options like display size). ParallelPreview's settings inside the shell's account are drawn like the shell's preferences, so they don't look like a separate card with a save button; the styles exist only in the shell, and the plugin doesn't copy their values.
export const SHELL_SETTINGS = {
  section: 'preference-section',
  hint: 'preference-hint',
  options: 'display-size-options',
  optionChecked: 'text-checked',
} as const;
