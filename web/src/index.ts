// @parallelpreview/web: ParallelPreview's screens. Configure the shell first, then import screens from
// their modules (for example '@parallelpreview/web/src/pages/BoxesPage'); see ../README.md.
export { configureShell, isShellConfigured } from './shell';
export type { Shell, ShellConfig, ReactI18nextApi, VoiceApi, PlatformRequestOptions, PlatformResponse, IconComponent, ButtonProps } from './shell';
export { i18n, APP_LANGS, resolveAppLang, publicPageLang } from './i18n/config';
