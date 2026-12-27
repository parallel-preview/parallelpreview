// seenFlags: hints shown only once are remembered on this device (localStorage).
// If storage can't be read (private mode, blocked), treat it as unseen and show it; if it can't be written, it just shows once more next time. Tests pass a fake storage.
export type FlagStorage = Pick<Storage, 'getItem' | 'setItem'> | null;

export function deviceStorage(): FlagStorage {
  try { return typeof localStorage === 'undefined' ? null : localStorage; } catch { return null; }
}

export function readSeen(key: string, storage: FlagStorage = deviceStorage()): boolean {
  try { return storage?.getItem(key) === '1'; } catch { return false; }
}

export function markSeen(key: string, storage: FlagStorage = deviceStorage()): void {
  try { storage?.setItem(key, '1'); } catch { /* can't write: it just shows again next time */ }
}
