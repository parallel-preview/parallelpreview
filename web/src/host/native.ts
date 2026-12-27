// Native capabilities of the mobile shell: the host's Capacitor is already on window.Capacitor (the web version has it too, just without native implementations), so the plugin doesn't bundle its own @capacitor/core;
// native plugins are always obtained through its registerPlugin (requesting the same name twice returns the same one).

export interface PluginListenerHandle {
  remove: () => Promise<void>;
}

interface CapacitorGlobal {
  isNativePlatform?: () => boolean;
  getPlatform?: () => string;
  isPluginAvailable?: (name: string) => boolean;
  convertFileSrc?: (uri: string) => string;
  registerPlugin?: <T>(name: string) => T;
}

function capacitorGlobal(): CapacitorGlobal | null {
  return (globalThis as unknown as { Capacitor?: CapacitorGlobal }).Capacitor ?? null;
}

/** Inside the mobile shell (native iOS, Android) */
export function isNativePlatform(): boolean {
  return capacitorGlobal()?.isNativePlatform?.() === true;
}

export const Capacitor = {
  isNativePlatform,
  getPlatform: (): string => capacitorGlobal()?.getPlatform?.() || 'web',
  isPluginAvailable: (name: string): boolean => capacitorGlobal()?.isPluginAvailable?.(name) === true,
  convertFileSrc: (uri: string): string => capacitorGlobal()?.convertFileSrc?.(uri) ?? uri,
};

/** Gets a native plugin (by the name registered on the native side). Without Capacitor in the host, returns a stand-in whose every method rejects, so getting one at module load doesn't throw. */
export function registerPlugin<T>(name: string): T {
  const cap = capacitorGlobal();
  if (cap?.registerPlugin) return cap.registerPlugin<T>(name);
  const unavailable = () => Promise.reject(new Error(`Capacitor unavailable: ${name}`));
  return new Proxy({}, { get: () => unavailable }) as T;
}

/* eslint-disable @typescript-eslint/no-explicit-any */
/** The official plugins otherwise imported from '@capacitor/app' and friends: used like the packages (App.addListener, Keyboard.addListener…) */
export async function loadNative(): Promise<{
  App: any; Keyboard: any; Browser: any; FirebaseMessaging: any; Filesystem: any; AppLauncher: any; Clipboard: any; Share: any;
  Directory: { Cache: 'CACHE' };
}> {
  const get = (name: string) => registerPlugin<any>(name);
  return {
    App: get('App'),
    Keyboard: get('Keyboard'),
    Browser: get('Browser'),
    FirebaseMessaging: get('FirebaseMessaging'),
    Filesystem: get('Filesystem'),
    AppLauncher: get('AppLauncher'),
    Clipboard: get('Clipboard'),
    Share: get('Share'),
    Directory: { Cache: 'CACHE' },
  };
}
