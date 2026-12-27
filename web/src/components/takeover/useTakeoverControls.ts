import { useCallback, useEffect, useRef, useState } from 'react';
import { useTranslation } from '../../i18n/react';
import { useTakeoverSession } from '../../lib/useTakeoverSession';
import { bridge, isElectron } from '../../lib/platform';
import { elapsedSeconds, formatElapsed } from '../../lib/time';
import type { TakeoverStageHandle } from './TakeoverStage';

const PASTE_HINT_MS = 4000;

function useTicker(active: boolean): number {
  const [now, setNow] = useState(Date.now());
  useEffect(() => {
    if (!active) return;
    const id = setInterval(() => setNow(Date.now()), 1000);
    return () => clearInterval(id);
  }, [active]);
  return now;
}

// useTakeoverControls — takeover connection and control state. Shared by the standalone takeover page (TakeoverView) and the box page's takeover mode;
// the two differ only in which bar holds the status and buttons.
export function useTakeoverControls(boxId: string, token: string) {
  const { t } = useTranslation();
  const session = useTakeoverSession(boxId, token);
  const stageRef = useRef<TakeoverStageHandle>(null);
  const [softKeyboard, setSoftKeyboard] = useState(false);
  const [stageFocused, setStageFocused] = useState(false);
  const [captureAll, setCaptureAll] = useState(isElectron);
  // The paste button lights up briefly after a long press on the screen: long-pressing a field there only shows the box's own menu, which can't paste what the person copied on their phone
  const [pasteHint, setPasteHint] = useState(false);
  const pasteHintTimer = useRef<ReturnType<typeof setTimeout> | null>(null);
  const hintPaste = useCallback(() => {
    setPasteHint(true);
    if (pasteHintTimer.current) clearTimeout(pasteHintTimer.current);
    pasteHintTimer.current = setTimeout(() => setPasteHint(false), PASTE_HINT_MS);
  }, []);
  useEffect(() => () => { if (pasteHintTimer.current) clearTimeout(pasteHintTimer.current); }, []);
  const now = useTicker(!!session.takeover && session.status !== 'returned');

  const interactive = session.status === 'live' || session.status === 'reconnecting' || session.status === 'connecting';
  const finished = ['returned', 'ended', 'unauthorized', 'expired', 'gone', 'frozen', 'no_credits'].includes(session.status);

  // Electron: while the takeover page has focus and "capture all" is on, the main process removes menu accelerators so Cmd+W / Cmd+R and the rest all go to the box.
  useEffect(() => {
    const b = bridge();
    if (!b) return;
    b.setKeyboardCapture(captureAll && stageFocused && interactive);
    return () => b.setKeyboardCapture(false);
  }, [captureAll, stageFocused, interactive]);

  useEffect(() => {
    const b = bridge();
    if (!b) return;
    b.setViewingBox(boxId);
    const off = b.onKeyboardCaptureLost(() => setStageFocused(false));
    return () => {
      off();
      b.setViewingBox(null);
    };
  }, [boxId]);

  // Hand back happens on one press, with no question and no message: to talk to the agent, use the input box at the bottom of the box page.
  const handleReturn = useCallback(async () => {
    try {
      await session.returnToAi('');
    } catch {
      // The error is already in session.returnError and shown at the top; pressing hand back again retries
    }
  }, [session]);

  // After takeover ends (handed back, expired, box stopped), "AI is waiting" is no longer shown; a takeover the person started themselves isn't the AI waiting either.
  const openTakeover = session.takeover && !finished ? session.takeover : null;
  const waitingNote = openTakeover?.note || '';
  const waitedFor = openTakeover && !openTakeover.byHuman ? formatElapsed(elapsedSeconds(openTakeover.requestedAt, now), t) : '';

  return {
    session,
    stageRef,
    softKeyboard,
    setSoftKeyboard,
    setStageFocused,
    captureAll,
    setCaptureAll,
    pasteHint,
    hintPaste,
    interactive,
    finished,
    openTakeover,
    waitingNote,
    waitedFor,
    handleReturn,
  };
}

export type TakeoverControls = ReturnType<typeof useTakeoverControls>;
