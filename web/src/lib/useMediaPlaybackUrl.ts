import { useRef } from 'react';

// The signed URL for the same file changes with background refreshes. A playing src stays fixed until the file changes or an explicit reload;
// otherwise WebKit interrupts playback, exits fullscreen and reloads from 0 seconds.
export function useMediaPlaybackUrl(key: string, url: string | undefined): string | undefined {
  const source = useRef({ key, url });
  if (source.current.key !== key || !source.current.url) source.current = { key, url };
  return source.current.url;
}
