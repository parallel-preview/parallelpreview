import { useEffect, useRef } from 'react';
import { isNativeApp, onAppStateChange } from './host/platform';

export function useStopInBackground(onBackground: () => void, onForeground?: () => void) {
  const handler = useRef(onBackground);
  handler.current = onBackground;
  const foreground = useRef(onForeground);
  foreground.current = onForeground;
  useEffect(() => {
    // Save before a native mobile app suspends the microphone, and pick up again when it comes back.
    // Switching browser tabs or desktop windows must keep the review active.
    // visibilitychange and appStateChange both fire for the same switch: handlers must be idempotent.
    if (!isNativeApp()) return;
    const changed = () => { if (document.visibilityState === 'hidden') handler.current(); else foreground.current?.(); };
    document.addEventListener('visibilitychange', changed);
    let removed = false;
    let unsubscribe: (() => void) | undefined;
    void onAppStateChange((active) => {
      if (active) foreground.current?.(); else handler.current();
    }).then((remove) => { if (removed) remove(); else unsubscribe = remove; });
    return () => { removed = true; document.removeEventListener('visibilitychange', changed); unsubscribe?.(); };
  }, []);
}
