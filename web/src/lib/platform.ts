import { openExternalUrl } from '../shell';
import { loadNative } from '../host/native';
export interface PsbxBridge {
  // The desktop app's product pages (handled in the desktop main process): each page is addressed by id, and several
  // can be open at once
  nativeReview?: {
    open(options: {id:string; url:string; rect:{x:number;y:number;width:number;height:number;viewportWidth:number}; script:string; startScript:string; parked?:boolean}):Promise<{ok:boolean}>;
    rect(options:{id:string; rect:{x:number;y:number;width:number;height:number;viewportWidth:number}; parked?:boolean}):Promise<void>;
    snapshot(options:{id:string}):Promise<{data:string}>;
    events(options:{id:string}):Promise<{events:unknown[]}>;
    visible(options:{id:string; visible:boolean}):Promise<void>;
    close(options:{id:string; all?:boolean}):Promise<void>;
    onPageEvent?(callback:(event:import('./nativeReview').ReviewPageEvent)=>void):()=>void;
  };
  platform: string;
  getAppVersion: () => string;
  notifyReady: () => void;
  setSession: (token: string | null) => void;
  setViewingBox: (boxId: string | null) => void;
  setKeyboardCapture: (active: boolean) => void;
  openExternal: (url: string) => Promise<boolean>;
  readClipboardText: () => Promise<string>;
  writeClipboardText: (text: string) => Promise<boolean>;
  // Text recognition on takeover screenshots: JPEG base64 → each text run with its 0–1 position; null when this
  // computer cannot recognize text. Older desktop builds lack it
  recognizeScreenText?: (image: string) => Promise<{ text: string; x: number; y: number; w: number; h: number }[] | null>;
  checkForUpdates: () => Promise<{ ok: boolean; updateAvailable?: boolean; version?: string; error?: string }>;
  restartAndUpdate: () => void;
  onDeepLink: (cb: (link: { kind: 'box'; boxId: string; token: string } | { kind: 'billing' } | { kind: 'suggestions' }) => void) => () => void;
  onAuthCallback: (cb: (data: Record<string, string>) => void) => () => void;
  onOpenBox: (cb: (data: { boxId: string; takeoverUrl: string; takeoverId: string }) => void) => () => void;
  onKeyboardCaptureLost: (cb: () => void) => () => void;
  onUpdateDownloaded: (cb: (info: { version: string }) => void) => () => void;
  onUpdateError: (cb: (info: { message: string }) => void) => () => void;
}

declare global {
  interface Window {
    psbx?: PsbxBridge;
    Capacitor?: { isNativePlatform?: () => boolean; getPlatform?: () => string };
  }
}

// Only look at ParallelPreview's own preload: the shared renderer also installs a shim of the desktop IPC interface on
// web and Capacitor, and checking that would mistake an iPhone for the desktop app.
export const isElectron = typeof window !== 'undefined' && typeof window.psbx !== 'undefined';

export const isCapacitor = typeof window !== 'undefined'
  && window.self === window.top
  && !!window.Capacitor
  && typeof window.Capacitor.isNativePlatform === 'function'
  && window.Capacitor.isNativePlatform();

export const isWeb = !isElectron && !isCapacitor;

export type Shell = 'web' | 'electron' | 'capacitor';

export const currentShell: Shell = isElectron ? 'electron' : isCapacitor ? 'capacitor' : 'web';

export interface ShellFeatures {
  // Entry points to billing (title bar, any link to plans or buying credits)
  billing: boolean;
  // The account page shows the command for connecting an agent
  agentSetupCommand: boolean;
  // "Open in desktop app" in the takeover list
  openInDesktopApp: boolean;
}

// shellFeatures: what each shell can show. The mobile shells (Capacitor iOS / Android) drop things per store rules,
// while web and desktop keep everything: no payment or billing entry points (Apple 3.1.1, Google Play payments
// policy); iOS copy must not name third-party products, and the agent setup command is itself a specific product's
// command, so it is left out too (both mobile shells share one web build, so both drop it); "Open in desktop app"
// only makes sense on web (the desktop app is itself the desktop app, and phones have none).
export function shellFeatures(shell: Shell): ShellFeatures {
  return {
    billing: shell !== 'capacitor',
    agentSetupCommand: shell !== 'capacitor',
    openInDesktopApp: shell === 'web',
  };
}

export const shellHas: ShellFeatures = shellFeatures(currentShell);

export const isEmbedded = typeof window !== 'undefined' && window.self !== window.top;

export const isMacOS = typeof navigator !== 'undefined' && /Mac|iPhone|iPad|iPod/.test(navigator.platform);

export const hasTouch = typeof navigator !== 'undefined' && navigator.maxTouchPoints > 0;

export function bridge(): PsbxBridge | undefined {
  return typeof window !== 'undefined' ? window.psbx : undefined;
}

export type AppPlatform = 'ios' | 'android' | 'electron' | 'web';

// Sign-in needs the operating system (only iOS has Apple's system sheet, and iOS lists Apple first), while shellHas
// only knows the shell, so the mobile shell is split further into iOS and Android here; the web build opened in a
// mobile browser counts as web. Decided at load time, like currentShell.
export const currentPlatform: AppPlatform = currentShell !== 'capacitor'
  ? currentShell
  : window.Capacitor?.getPlatform?.() === 'android' ? 'android' : 'ios';

export function openExternal(url: string): void {
  const b = bridge();
  if (b) {
    void b.openExternal(url);
    return;
  }
  void openExternalUrl(url);
}

// openAppLink: opens a link to another app (cubelv://…), letting the system find the installed app. Separate from
// openExternal because: on web, openExternalUrl uses window.open, which would open an extra blank tab, so we navigate
// directly (the browser asks whether to open the app; if it is not installed nothing happens); the mobile shell hands
// it straight to AppLauncher (bypassing openExternalUrl's share link interception); desktop hands it to the main
// process's shell.openExternal as usual (which only allows https and allowlisted app schemes).
export function openAppLink(url: string): void {
  const b = bridge();
  if (b) {
    void b.openExternal(url).catch((error: unknown) => console.warn('[platform] failed to open app link:', (error as Error)?.message));
    return;
  }
  if (isCapacitor) {
    void loadNative()
      .then(({ AppLauncher }) => AppLauncher.openUrl({ url }))
      .catch((error: unknown) => console.warn('[platform] failed to open app link:', (error as Error)?.message));
    return;
  }
  window.location.assign(url);
}
