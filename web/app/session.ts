// How this browser signs in to a self-hosted server (localStorage accessToken, the key the screens read): the owner
// token or an API key, sent as Authorization: Bearer. A link with #token=<it> signs in, which is what the server
// prints when it starts; otherwise the sign-in page asks for one.
const KEY = 'accessToken';
const listeners = new Set<() => void>();

export function readToken(): string {
  try { return localStorage.getItem(KEY) || ''; } catch { return ''; }
}

export function writeToken(token: string): void {
  try {
    if (token) localStorage.setItem(KEY, token);
    else localStorage.removeItem(KEY);
  } catch { /* private mode: stays signed out */ }
  for (const listener of listeners) listener();
}

export function subscribeToken(listener: () => void): () => void {
  listeners.add(listener);
  const onStorage = (event: StorageEvent) => { if (event.key === KEY) listener(); };
  window.addEventListener('storage', onStorage);
  return () => { listeners.delete(listener); window.removeEventListener('storage', onStorage); };
}

/** Takes #token=<key> off the address (so it is not left in history) and keeps it. */
export function adoptTokenFromFragment(): void {
  const params = new URLSearchParams(location.hash.replace(/^#/, ''));
  const token = params.get('token');
  if (!token) return;
  writeToken(token);
  params.delete('token');
  const rest = params.toString();
  history.replaceState(history.state, '', `${location.pathname}${location.search}${rest ? `#${rest}` : ''}`);
}
