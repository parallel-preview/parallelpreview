/* eslint-disable @typescript-eslint/no-explicit-any */
import type { ButtonHTMLAttributes, ComponentProps, ComponentType, FC, InputHTMLAttributes, ReactNode, RefAttributes, SelectHTMLAttributes, SVGProps, TextareaHTMLAttributes } from 'react';
import type { Checkbox as CheckboxPrimitive, Dialog as DialogPrimitive, Switch as SwitchPrimitive, Tabs as TabsPrimitive, ToggleGroup as ToggleGroupPrimitive } from 'radix-ui';
import type * as Review from '@parallelpreview/review';
import type { i18n as I18n } from 'i18next';
import type * as ReactI18next from '../i18n/react';

// The app shell ParallelPreview's screens run in. The screens never import a design system, a speech
// pipeline or the review components directly: they import them from here, and whoever mounts the
// screens calls configureShell() first (before importing any screen module) with its own.
//
//  - The standalone app (../../app) passes plain components and @parallelpreview/review.
//  - An app that embeds these screens as a plugin passes its own buttons, dialogs, icons, speech
//    pipeline and review components (one instance shared with the rest of that app).
//
// Every name is a live binding: modules read the configured value when they use it.

export type IconComponent = ComponentType<SVGProps<SVGSVGElement>>;

export type ButtonVariant = 'default' | 'destructive' | 'outline' | 'secondary' | 'ghost' | 'link';
export type ButtonSize = 'default' | 'sm' | 'lg' | 'icon' | 'icon-sm' | 'icon-lg';
export type ButtonProps = ButtonHTMLAttributes<HTMLButtonElement> & RefAttributes<HTMLButtonElement> & {
  variant?: ButtonVariant | null; size?: ButtonSize | null; asChild?: boolean;
};

export interface PlatformRequestOptions {
  /** Path on the API (`/v1/boxes`) or a full URL */
  url: string;
  method?: 'GET' | 'POST' | 'PUT' | 'DELETE' | 'PATCH';
  headers?: Record<string, string>;
  body?: unknown;
  form?: FormData;
  signal?: AbortSignal;
  /** Do not send the signed-in user's token (guests, or an Authorization header of its own) */
  anonymous?: boolean;
}
export interface PlatformResponse<T> { ok: boolean; status: number; data: T }

export type TranscriptionTarget = string | { url: string; headers?: Record<string, string>; sessionUpdate?: object };
export type TranscriptionConnect = () => Promise<TranscriptionTarget>;
export type PolishComplete = (req: { system: string; user: string; schema?: object | null; timeoutMs?: number; signal?: AbortSignal }) => Promise<string>;
export interface PolishRevert { base: string; raw: string; text: string; written: string }
export interface OcrItem { text: string; x: number; y: number; w: number; h: number }
export type VoiceNotice = Review.VoiceNotice;
export type VoiceDictation = Review.VoiceDictation;
export interface ReviewPolishContext {
  app?: string; bundle?: string; window?: string; url?: string; screen?: string;
  field?: { known?: boolean; editable?: boolean; role?: string; subrole?: string; label?: string; before?: string; after?: string; selected?: string; secure?: boolean };
}
export interface VoicePolishOptions {
  complete: PolishComplete;
  hedge?: number;
  context: (input: { before: string; transcript: string }) => ReviewPolishContext | Promise<ReviewPolishContext>;
  onStart?: () => void;
}
export interface VoiceDictationOptions {
  connect: TranscriptionConnect;
  getInput: () => string;
  setInput: (value: string) => void;
  onSend: () => void;
  onStart?: () => void;
  onAudio?: (audio: Blob) => void;
  polish?: VoicePolishOptions | null;
  onDeferToJarvisVoice?: () => void;
  onNotice?: (notice: VoiceNotice) => void;
  getMicrophone?: () => Promise<MediaStream>;
  onTiming?: (timing: { totalMs: number; transcriptMs: number; polishMs: number | null }) => void;
  log?: (message: string) => void;
  live?: { previewConnect?: (() => Promise<string>) | null } | null;
}
export interface VoiceDictationBarProps {
  isPreparing: boolean;
  isTranscribing: boolean;
  isPolishing?: boolean;
  isRecognizing?: boolean;
  audioLevels: number[];
  transcript?: string;
  placeholder?: string;
  onCancel: () => void;
  onSend?: () => void;
  onDiscard?: () => void;
  surface?: 'raised' | 'field';
}
/** Dictation into text boxes. */
export interface VoiceApi {
  /** This app has no speech to text: the screens show no microphone. */
  unavailable?: true;
  useDictation(options: VoiceDictationOptions): VoiceDictation;
  alwaysLive?: true;
  DictationBar: FC<VoiceDictationBarProps>;
  revertPolish(current: string, revert: PolishRevert, readBack?: string): string | null;
  joinScreen(sections: (string | null | undefined)[], opts?: { maxChars?: number }): string;
  ocrText(items: OcrItem[] | null | undefined, opts?: { maxChars?: number }): string;
  [extra: string]: unknown;
}

/** Where the ParallelPreview server is and which addresses are this app's own. */
export interface ShellConfig {
  /** Base of the server's API, e.g. https://pp.example.com (the screens call `${apiOrigin}/v1/...`); '' for the same origin */
  apiOrigin: string;
  /** The web app's own origin: links handed out point here */
  appOrigin: string;
  /** Host names that open in this app (review and design links); the first is the canonical one */
  appHosts: readonly string[];
  /** Shown in About and sent with logs */
  environment: string;
  /** What someone can offer testers here; everything when absent. 'points' needs a server that holds them. */
  rewards?: readonly ('none' | 'points' | 'cash')[];
  /** Written before an amount of money offered to testers: '$', 'NT$', '€' */
  cashSign: string;
}

/** react-i18next as the app loaded it: the screens' hooks and providers come from the app's copy */
export interface ReactI18nextApi {
  useTranslation: typeof ReactI18next.useTranslation;
  I18nextProvider: ComponentType<ComponentProps<typeof ReactI18next.I18nextProvider>>;
}

export interface Shell {
  config: ShellConfig;
  /**
   * The app's i18next instance: the screens make their own instance from it (createInstance) and follow
   * its language. With react-i18next, from the app's own copies, so one app never runs two.
   */
  i18next: I18n;
  reactI18next: ReactI18nextApi;
  /**
   * Strings this app words its own way, by language and key, laid over the screens' own: an app that opens
   * boxes from its conversations can name itself in `boxBackToOrigin`, for example. Missing keys keep the
   * screens' wording.
   */
  messages?: Partial<Record<string, Record<string, string>>>;
  // Components (shadcn/ui names and props; Radix primitives underneath)
  Button: ComponentType<ButtonProps>;
  Checkbox: ComponentType<ComponentProps<typeof CheckboxPrimitive.Root>>;
  Dialog: ComponentType<ComponentProps<typeof DialogPrimitive.Root>>;
  DialogContent: ComponentType<ComponentProps<typeof DialogPrimitive.Content> & { showCloseButton?: boolean; [prop: string]: unknown }>;
  DialogDescription: ComponentType<ComponentProps<typeof DialogPrimitive.Description>>;
  DialogFooter: ComponentType<ComponentProps<'div'>>;
  DialogHeader: ComponentType<ComponentProps<'div'>>;
  DialogTitle: ComponentType<ComponentProps<typeof DialogPrimitive.Title>>;
  Input: ComponentType<InputHTMLAttributes<HTMLInputElement> & RefAttributes<HTMLInputElement>>;
  NativeSelect: ComponentType<SelectHTMLAttributes<HTMLSelectElement> & RefAttributes<HTMLSelectElement>>;
  Switch: ComponentType<ComponentProps<typeof SwitchPrimitive.Root>>;
  Tabs: ComponentType<ComponentProps<typeof TabsPrimitive.Root>>;
  TabsContent: ComponentType<ComponentProps<typeof TabsPrimitive.Content>>;
  TabsList: ComponentType<ComponentProps<typeof TabsPrimitive.List>>;
  TabsTrigger: ComponentType<ComponentProps<typeof TabsPrimitive.Trigger>>;
  Textarea: ComponentType<TextareaHTMLAttributes<HTMLTextAreaElement> & RefAttributes<HTMLTextAreaElement>>;
  ToggleGroup: ComponentType<ComponentProps<typeof ToggleGroupPrimitive.Root>>;
  ToggleGroupItem: ComponentType<ComponentProps<typeof ToggleGroupPrimitive.Item>>;
  /** Outline icons by name (arrow-left, settings, close, check, copy, share, trash, ...) */
  iconRegistry: Record<string, IconComponent>;
  cn: (...classes: any[]) => string;
  // Platform
  getAppInfo: () => { version?: string; runtime?: string; [key: string]: unknown };
  platformRequest: <T = unknown>(options: PlatformRequestOptions) => Promise<PlatformResponse<T>>;
  openExternalUrl: (url: string) => Promise<boolean>;
  saveBlobToDisk: (blob: Blob, fileName: string, mimeType?: string) => Promise<boolean>;
  /** Hides the app's floating buttons until the returned function is called */
  hideFloatingButtons: () => () => void;
  pageHistoryBack?: () => void;
  /** Asks a guest to sign in; resolves true once signed in */
  requireLogin: (options: { reason?: string; [option: string]: unknown }) => Promise<boolean>;
  useIsSignedIn: () => boolean;
  /** On a public page: where it is and who opens it; null inside the signed-in app */
  usePublicPageRoute: () => any;
  setPublicPageHead: (head: { title?: string; description?: string; about?: string; [field: string]: unknown }) => void;
  /** Puts the theme the user picked last on <html> (public pages render before any app chrome) */
  applyPreferredThemeToRoot: () => void;
  /** Where the sign-in page is; returnTo comes back after signing in */
  loginUrl: (next?: string, draft?: string) => string;
  /** The web app's base path (e.g. '/' or '/app/') */
  APP_BASE: string;
  /** The path to come back to on a public page after signing in */
  publicSitePageReturnPath: (...args: any[]) => string;
  voice: VoiceApi;
  // Review: the components and drafts from @parallelpreview/review, as this app configured them
  review: typeof Review;
}

export let shellConfig: ShellConfig;
export let shellI18next: Shell['i18next'];
export let reactI18next: Shell['reactI18next'];
export let shellMessages: NonNullable<Shell['messages']>;
export let Button: Shell['Button'];
export let Checkbox: Shell['Checkbox'];
export let Dialog: Shell['Dialog'];
export let DialogContent: Shell['DialogContent'];
export let DialogDescription: Shell['DialogDescription'];
export let DialogFooter: Shell['DialogFooter'];
export let DialogHeader: Shell['DialogHeader'];
export let DialogTitle: Shell['DialogTitle'];
export let Input: Shell['Input'];
export let NativeSelect: Shell['NativeSelect'];
export let Switch: Shell['Switch'];
export let Tabs: Shell['Tabs'];
export let TabsContent: Shell['TabsContent'];
export let TabsList: Shell['TabsList'];
export let TabsTrigger: Shell['TabsTrigger'];
export let Textarea: Shell['Textarea'];
export let ToggleGroup: Shell['ToggleGroup'];
export let ToggleGroupItem: Shell['ToggleGroupItem'];
export let iconRegistry: Shell['iconRegistry'];
export let cn: Shell['cn'];
export let getAppInfo: Shell['getAppInfo'];
export let platformRequest: Shell['platformRequest'];
export let openExternalUrl: Shell['openExternalUrl'];
export let saveBlobToDisk: Shell['saveBlobToDisk'];
export let hideFloatingButtons: Shell['hideFloatingButtons'];
export let pageHistoryBack: Shell['pageHistoryBack'];
export let requireLogin: Shell['requireLogin'];
export let useIsSignedIn: Shell['useIsSignedIn'];
export let usePublicPageRoute: Shell['usePublicPageRoute'];
export let setPublicPageHead: Shell['setPublicPageHead'];
export let applyPreferredThemeToRoot: Shell['applyPreferredThemeToRoot'];
export let loginUrl: Shell['loginUrl'];
export let APP_BASE: Shell['APP_BASE'];
export let publicSitePageReturnPath: Shell['publicSitePageReturnPath'];
export let voice: Shell['voice'];

// Review (see @parallelpreview/review for what each does)
export type ReportDraft = Review.ReportDraft;
export type ReportNote = Review.ReportNote;
export type ReportLabel = Review.ReportLabel;
export type TranscriptSegment = Review.TranscriptSegment;
export type ReviewDictation = Review.ReviewDictation;
export type ReportSource = Review.ReportSource;
export type RecordingSource = Review.RecordingSource;
export type ReportDictationHook = Review.ReportDictationHook;
export type ReviewRecorder = Review.ReviewRecorder;
export type ReviewRecording = Review.ReviewRecording;
export type ReviewRecordingOptions = Review.ReviewRecordingOptions;
export type ReviewRecordingStatus = Review.ReviewRecordingStatus;
export let ReportEditor: typeof Review.ReportEditor;
export let ReviewControls: typeof Review.ReviewControls;
export let captureFrame: typeof Review.captureFrame;
export let editReportNote: typeof Review.editReportNote;
export let finishSentReportDraft: typeof Review.finishSentReportDraft;
export let frameSize: typeof Review.frameSize;
export let grantVoiceConsent: typeof Review.grantVoiceConsent;
export let hasVoiceConsent: typeof Review.hasVoiceConsent;
export let joinRecordings: typeof Review.joinRecordings;
export let pruneReportDrafts: typeof Review.pruneReportDrafts;
export let readReportDraft: typeof Review.readReportDraft;
export let recordingTime: typeof Review.recordingTime;
export let reportDraftKey: typeof Review.reportDraftKey;
export let reviewLaserScript: typeof Review.reviewLaserScript;
export let startReviewRecording: typeof Review.startReviewRecording;
export let updateReportDraft: typeof Review.updateReportDraft;
export let useReportDraft: typeof Review.useReportDraft;
export let useReviewLaser: typeof Review.useReviewLaser;
export let useStopInBackground: typeof Review.useStopInBackground;

// One shell per page: kept on globalThis too, so a second copy of this module (a bundle that inlined it,
// a test that reloaded its modules) comes up configured the same way.
const SHELL_KEY = Symbol.for('parallelpreview.shell');
type ShellGlobal = { [SHELL_KEY]?: Shell };

let configured = false;

export function isShellConfigured(): boolean {
  return configured;
}

function apply(shell: Shell): void {
  shellConfig = shell.config;
  shellI18next = shell.i18next;
  reactI18next = shell.reactI18next;
  shellMessages = shell.messages ?? {};
  ({
    Button, Checkbox, Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle, Input, NativeSelect, Switch,
    Tabs, TabsContent, TabsList, TabsTrigger, Textarea, ToggleGroup, ToggleGroupItem, iconRegistry, cn,
    getAppInfo, platformRequest, openExternalUrl, saveBlobToDisk, hideFloatingButtons, pageHistoryBack, requireLogin,
    useIsSignedIn, usePublicPageRoute, setPublicPageHead, applyPreferredThemeToRoot, loginUrl, APP_BASE,
    publicSitePageReturnPath, voice,
  } = shell);
  ({
    ReportEditor, ReviewControls, captureFrame, editReportNote,
    finishSentReportDraft, frameSize, grantVoiceConsent, hasVoiceConsent, joinRecordings, pruneReportDrafts, readReportDraft,
    recordingTime, reportDraftKey, reviewLaserScript, startReviewRecording, updateReportDraft, useReportDraft, useReviewLaser,
    useStopInBackground,
  } = shell.review);
  configured = true;
}

/** Hands the screens their shell. Call once, before importing any screen module. */
export function configureShell(shell: Shell): void {
  (globalThis as ShellGlobal)[SHELL_KEY] = shell;
  apply(shell);
}

const earlier = (globalThis as ShellGlobal)[SHELL_KEY];
if (earlier) apply(earlier);

export type { ReactNode };
