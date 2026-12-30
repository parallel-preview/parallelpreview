import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { endpoints } from '../config/api';
import { api, ApiError } from '../api/client';
import type { BoxInfo, InputMessage, ScreenInfo, Takeover, WakeProgress } from '../api/types';
import { ScreencastClient } from './screencast';
import { InputChannel, type InputChannelState } from './inputChannel';
import { canDecodeH264, H264Player } from './h264Player';

// no_credits: the box is frozen and its owner is out of credits, so control can't wake it.
export type SessionStatus = 'connecting' | 'live' | 'reconnecting' | 'ended' | 'unauthorized' | 'expired' | 'gone' | 'frozen' | 'returned' | 'no_credits';

// Before there is a picture, which step the connection is actually stuck on. The three steps match three things really happening:
// dialing is the WebSocket handshake not yet done; waking is control, having accepted the connection, unfreezing the box and opening its stream
// (the longest stretch for a frozen box, and before hello, so the client only sees "socket open but no messages"); freezing, moving and restoring are that
// stretch when control says the box is still going to sleep, being copied to another host, or coming back from its archive;
// encoding is the box already sending, waiting for the encoder's first keyframe. phone is the box awake while its frozen phone is still coming back (from control's waking message;
// an iPhone booting and reopening the app it had before freezing, or Android loading its snapshot, each takes about half a minute); wakePhone is which platform.
export type ConnectPhase = 'dialing' | 'waking' | 'freezing' | 'moving' | 'restoring' | 'phone' | 'encoding';

// The step a waking message stands for. A box resuming where it was, or doing something this version has no text for, is just waking.
export function wakingPhase({ phase, doing }: Pick<WakeProgress, 'phase' | 'doing'>): ConnectPhase {
  if (phase === 'phone') return 'phone';
  return doing === 'freezing' || doing === 'moving' || doing === 'restoring' ? doing : 'waking';
}

// How long the view size (phone rotation, window resize) must settle before telling the box: sending throughout a resize makes the box keep resizing and restarting capture.
const VIEW_SIZE_DEBOUNCE_MS = 400;

export interface TakeoverSession {
  status: SessionStatus;
  // null once there is a picture; before that, which step it's stuck on and when that step started.
  phase: ConnectPhase | null;
  phaseSince: number;
  wakePhone: string;
  // Connect again: after the box froze from idling and the screen connection ended (status frozen), pressing Wake reconnects and control wakes it over the connection.
  reconnect: () => void;
  frameUrl: string | null;
  // With H.264 the picture is drawn on this canvas and frameUrl is null; with MJPEG the reverse.
  frameCanvas: HTMLCanvasElement | null;
  frameCount: number;
  box: BoxInfo | null;
  takeover: Takeover | null;
  viewers: number;
  screen: ScreenInfo | null;
  screenSource: 'screen' | 'device' | null;
  // Whether the field currently focused in the box accepts typing. Phone takeovers show and hide the soft keyboard by it (TakeoverStage).
  // Boxes or controls that don't send it leave it false, and the keyboard stays on the keyboard button.
  boxEditable: boolean;
  // Whether the box understands press and release (hello's press). Long press and drag are sent only then; otherwise only tap and scroll.
  pressInput: boolean;
  inputState: InputChannelState;
  sendInput: (message: InputMessage) => void;
  // reportViewSize: how big (in CSS pixels) the area showing the screen is for the person taking over. The box's screen is resized to match:
  // a phone takeover sees the mobile web layout, one point per point, without shrinking or rotating. Boxes attached to a phone don't send it (that screen can't be resized).
  reportViewSize: (width: number, height: number) => void;
  returnToAi: (note: string) => Promise<void>;
  returning: boolean;
  returnError: string | null;
  returnedNote: string | null;
}

export function useTakeoverSession(boxId: string, token: string): TakeoverSession {
  const [status, setStatus] = useState<SessionStatus>('connecting');
  const [phase, setPhase] = useState<ConnectPhase>('dialing');
  const [phaseSince, setPhaseSince] = useState(() => Date.now());
  const [wakePhone, setWakePhone] = useState('');
  const wakePhase = useRef<ConnectPhase | null>(null);
  const [round, setRound] = useState(0);
  const [frameUrl, setFrameUrl] = useState<string | null>(null);
  const [frameCanvas, setFrameCanvas] = useState<HTMLCanvasElement | null>(null);
  const [frameCount, setFrameCount] = useState(0);
  // Ask the browser whether it can decode H.264 before requesting it: a connection uses one codec from start to finish, never switching midway.
  const [codec, setCodec] = useState<'mjpeg' | 'h264' | null>(null);
  const [box, setBox] = useState<BoxInfo | null>(null);
  const [takeover, setTakeover] = useState<Takeover | null>(null);
  const [viewers, setViewers] = useState(0);
  const [screen, setScreen] = useState<ScreenInfo | null>(null);
  const [screenSource, setScreenSource] = useState<'screen' | 'device' | null>(null);
  const [boxEditable, setBoxEditable] = useState(false);
  const [pressInput, setPressInput] = useState(false);
  const [inputState, setInputState] = useState<InputChannelState>('closed');
  const [returning, setReturning] = useState(false);
  const [returnError, setReturnError] = useState<string | null>(null);
  const [returnedNote, setReturnedNote] = useState<string | null>(null);
  const inputRef = useRef<InputChannel | null>(null);
  const frameUrlRef = useRef<string | null>(null);
  const finalRef = useRef(false);
  // Screen source: 'device' is the phone attached to the box, whose screen size can't change, so reportViewSize isn't sent.
  const sourceRef = useRef<'screen' | 'device' | null>(null);
  const viewSizeRef = useRef<{ w: number; h: number } | null>(null);
  const sentSizeRef = useRef('');
  const viewSizeTimer = useRef<ReturnType<typeof setTimeout> | null>(null);

  // sendViewSize sends the last measured size to the box. Before connecting (hello) the source is unknown, so nothing is sent; hello after a reconnect sends it again.
  const sendViewSize = useCallback(() => {
    const size = viewSizeRef.current;
    const input = inputRef.current;
    if (!size || !input || finalRef.current || sourceRef.current !== 'screen') return;
    const key = `${size.w}x${size.h}`;
    if (key === sentSizeRef.current) return;
    sentSizeRef.current = key;
    input.send({ kind: 'screen', w: size.w, h: size.h });
  }, []);

  useEffect(() => {
    let alive = true;
    void canDecodeH264().then((ok) => {
      if (alive) setCodec(ok ? 'h264' : 'mjpeg');
    });
    return () => {
      alive = false;
    };
  }, []);

  useEffect(() => {
    finalRef.current = false;
    setStatus('connecting');
    setPhase('dialing');
    setPhaseSince(Date.now());
    setReturnedNote(null);
    if (!boxId || !token) {
      setStatus('unauthorized');
      return;
    }
    if (!codec) return;
    const input = new InputChannel(endpoints.boxInputWs(boxId, token), setInputState);
    inputRef.current = input;
    sourceRef.current = null;
    sentSizeRef.current = '';
    // The server decides the actual codec in hello: we only say we can take H.264;
    // boxes or controls that don't support it still send JPEG, decoded as it says.
    let streaming: 'mjpeg' | 'h264' = 'mjpeg';
    let player: H264Player | null = null;
    const client = new ScreencastClient(endpoints.boxScreencastWs(boxId, token, codec), (event) => {
      if (finalRef.current) return;
      switch (event.type) {
        case 'open':
          // A finished handshake doesn't mean a picture: control then unfreezes the box and opens its stream,
          // which can take tens of seconds. Say "waking the box" truthfully; control sends waking every two seconds with progress (switching to that line while the phone comes back).
          wakePhase.current = 'waking';
          setPhase('waking');
          setPhaseSince(Date.now());
          return;
        case 'binary': {
          if (streaming === 'h264') {
            player?.feed(event.bytes);
            return;
          }
          const url = URL.createObjectURL(new Blob([event.bytes], { type: 'image/jpeg' }));
          const previous = frameUrlRef.current;
          frameUrlRef.current = url;
          setFrameUrl(url);
          setFrameCount((n) => n + 1);
          if (previous) URL.revokeObjectURL(previous);
          return;
        }
        case 'message': {
          const message = event.message;
          if (message.type === 'hello' && message.codec === 'h264') {
            streaming = 'h264';
            if (player && !player.isClosed) {
              // Reconnect: keep drawing on the same canvas. A new player would leave the old canvas mounted, frozen on the frame from the disconnect.
              player.restart();
            } else {
              const p = new H264Player({
                // Hand over the canvas only after the first frame is drawn: before that it is 0x0, mounting it measures zero size,
                // and taps can't be mapped to coordinates (same reason an <img> only appears once it has a src).
                onFrame: () => {
                  setFrameCanvas(p.canvas);
                  setFrameCount((n) => n + 1);
                },
                onError: (m) => console.error('[screencast] h264:', m),
              });
              player = p;
            }
          }
          if (message.type === 'hello') {
            setStatus('live');
            setPhase('encoding');
            setPhaseSince(Date.now());
            sourceRef.current = message.source === 'device' ? 'device' : 'screen';
            setScreenSource(sourceRef.current);
            setPressInput(message.press === true);
            // Resend on every connect: the box may have reverted to 1280x800 while disconnected (it reverts after 5 seconds with no viewer)
            sentSizeRef.current = '';
            sendViewSize();
          }
          if (message.type === 'hello' || message.type === 'status') {
            if (message.box) setBox(message.box);
            if (message.takeover !== undefined) setTakeover(message.takeover);
            if (typeof message.viewers === 'number') setViewers(message.viewers);
            if (message.screen) setScreen(message.screen);
            return;
          }
          if (message.type === 'ime') {
            setBoxEditable(message.editable === true);
            return;
          }
          if (message.type === 'waking') {
            const next = wakingPhase(message);
            setWakePhone(message.phone || '');
            if (wakePhase.current !== next) {
              wakePhase.current = next;
              setPhase(next);
              setPhaseSince(Date.now());
            }
            return;
          }
          if (message.type === 'takeover_returned') {
            finalRef.current = true;
            setStatus('returned');
            client.stop();
            input.stop();
            return;
          }
          if (message.type === 'box_stopped' || message.type === 'box_frozen') {
            finalRef.current = true;
            setStatus(message.type === 'box_frozen' ? 'frozen' : 'gone');
            client.stop();
            input.stop();
            return;
          }
          if (message.type === 'error') {
            if (message.code === 'unauthorized' || message.code === 'expired' || message.code === 'gone' || message.code === 'no_credits') {
              finalRef.current = true;
              setStatus(message.code);
              client.stop();
              input.stop();
            }
          }
          return;
        }
        case 'close':
          if (event.willRetry) {
            setStatus('reconnecting');
            setPhase('dialing');
            setPhaseSince(Date.now());
            return;
          }
          finalRef.current = true;
          if (event.code === 4401 || event.code === 4403) setStatus('unauthorized');
          else if (event.code === 4410) setStatus('expired');
          else if (event.code === 4404) setStatus('gone');
          else if (event.code === 4412) setStatus('returned');
          else setStatus('ended');
          input.stop();
          return;
        default:
      }
    });
    client.start();
    input.start();
    return () => {
      client.stop();
      input.stop();
      player?.close();
      inputRef.current = null;
      sourceRef.current = null;
      if (frameUrlRef.current) {
        URL.revokeObjectURL(frameUrlRef.current);
        frameUrlRef.current = null;
      }
      setFrameUrl(null);
      setFrameCanvas(null);
      setFrameCount(0);
      setBox(null);
      setTakeover(null);
      setViewers(0);
      setBoxEditable(false);
      setScreenSource(null);
    };
  }, [boxId, token, codec, sendViewSize, round]);

  const sendInput = useCallback((message: InputMessage) => {
    inputRef.current?.send(message);
  }, []);

  const reportViewSize = useCallback((width: number, height: number) => {
    const w = Math.round(width);
    const h = Math.round(height);
    if (w <= 0 || h <= 0) return;
    viewSizeRef.current = { w, h };
    if (viewSizeTimer.current) clearTimeout(viewSizeTimer.current);
    // The first measurement (nothing sent yet) goes immediately; later changes wait until they settle
    if (!sentSizeRef.current) {
      viewSizeTimer.current = null;
      sendViewSize();
      return;
    }
    viewSizeTimer.current = setTimeout(() => {
      viewSizeTimer.current = null;
      sendViewSize();
    }, VIEW_SIZE_DEBOUNCE_MS);
  }, [sendViewSize]);

  useEffect(() => () => {
    if (viewSizeTimer.current) clearTimeout(viewSizeTimer.current);
  }, []);

  const returnToAi = useCallback(async (note: string) => {
    const takeoverId = takeover?.id;
    if (!takeoverId) return;
    setReturning(true);
    setReturnError(null);
    try {
      await api.returnTakeover(token, takeoverId, note);
      finalRef.current = true;
      setReturnedNote(note);
      setStatus('returned');
    } catch (error) {
      // When unreachable, message is already the app's own "connection failed"; don't show the internal code network
      setReturnError(error instanceof ApiError ? (error.status === 0 ? error.message : error.code) : (error as Error).message);
      throw error;
    } finally {
      setReturning(false);
    }
  }, [takeover?.id, token]);

  const reconnect = useCallback(() => setRound((value) => value + 1), []);

  return useMemo(() => ({
    status,
    phase: frameUrl || frameCanvas ? null : phase,
    phaseSince,
    wakePhone,
    reconnect,
    frameUrl,
    frameCanvas,
    frameCount,
    box,
    takeover,
    viewers,
    screen,
    screenSource,
    boxEditable,
    pressInput,
    inputState,
    sendInput,
    reportViewSize,
    returnToAi,
    returning,
    returnError,
    returnedNote,
  }), [status, phase, phaseSince, wakePhone, reconnect, frameUrl, frameCanvas, frameCount, box, takeover, viewers, screen, screenSource, boxEditable, pressInput, inputState, sendInput, reportViewSize, returnToAi, returning, returnError, returnedNote]);
}
