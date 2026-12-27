import type { ScreencastServerMessage } from '../api/types';

export type ScreencastEvent =
  | { type: 'binary'; bytes: Uint8Array<ArrayBuffer> }
  | { type: 'message'; message: ScreencastServerMessage }
  | { type: 'open' }
  | { type: 'close'; code: number; reason: string; willRetry: boolean };

export type ParsedScreencastData =
  | { type: 'binary'; bytes: Uint8Array<ArrayBuffer> }
  | { type: 'message'; message: ScreencastServerMessage }
  | null;

// Downstream: text is a JSON status message; binary is one JPEG or, when the server says h264 in hello, one access unit.
// Always received as arraybuffer, not Blob: Blob-to-bytes is async, and awaiting each frame lets them arrive out of order,
// while H.264 frames depend on each other and can't be decoded out of order. hello's codec decides which kind; this only deals in raw bytes.
export function parseScreencastData(data: unknown): ParsedScreencastData {
  if (typeof data === 'string') {
    try {
      const message = JSON.parse(data) as ScreencastServerMessage;
      if (!message || typeof message !== 'object' || typeof (message as { type?: unknown }).type !== 'string') return null;
      return { type: 'message', message };
    } catch {
      return null;
    }
  }
  if (data instanceof ArrayBuffer) return { type: 'binary', bytes: new Uint8Array(data) };
  if (data instanceof Uint8Array && data.buffer instanceof ArrayBuffer) return { type: 'binary', bytes: data as Uint8Array<ArrayBuffer> };
  return null;
}

// These close codes mean reconnecting won't help: bad or expired token, box gone, already handed back.
export const FINAL_CLOSE_CODES: Record<number, string> = {
  4401: 'unauthorized',
  4403: 'unauthorized',
  4404: 'gone',
  4410: 'expired',
  4412: 'returned',
};

export function isFinalCloseCode(code: number): boolean {
  return code in FINAL_CLOSE_CODES;
}

const PING_MS = 25000;
const RECONNECT_BASE_MS = 800;
const RECONNECT_MAX_MS = 10000;

export class ScreencastClient {
  private ws: WebSocket | null = null;
  private stopped = false;
  private attempts = 0;
  private reconnectTimer: ReturnType<typeof setTimeout> | null = null;
  private pingTimer: ReturnType<typeof setInterval> | null = null;

  constructor(private readonly url: string, private readonly onEvent: (event: ScreencastEvent) => void) {}

  start(): void {
    this.stopped = false;
    this.open();
  }

  stop(): void {
    this.stopped = true;
    this.clearTimers();
    if (this.ws) {
      const ws = this.ws;
      this.ws = null;
      ws.onclose = null;
      ws.onmessage = null;
      try { ws.close(1000, 'client closed'); } catch { /* ignore */ }
    }
  }

  private open(): void {
    if (this.stopped) return;
    const ws = new WebSocket(this.url);
    ws.binaryType = 'arraybuffer';
    this.ws = ws;
    ws.onopen = () => {
      this.attempts = 0;
      this.onEvent({ type: 'open' });
      this.pingTimer = setInterval(() => {
        if (ws.readyState === WebSocket.OPEN) ws.send(JSON.stringify({ type: 'ping' }));
      }, PING_MS);
    };
    ws.onmessage = (event) => {
      const parsed = parseScreencastData(event.data);
      if (!parsed) return;
      this.onEvent(parsed);
    };
    ws.onerror = () => {};
    ws.onclose = (event) => {
      if (this.pingTimer) { clearInterval(this.pingTimer); this.pingTimer = null; }
      if (this.ws === ws) this.ws = null;
      const willRetry = !this.stopped && !isFinalCloseCode(event.code);
      this.onEvent({ type: 'close', code: event.code, reason: event.reason, willRetry });
      if (!willRetry) return;
      this.attempts += 1;
      const delay = Math.min(RECONNECT_MAX_MS, RECONNECT_BASE_MS * 2 ** Math.min(this.attempts, 4));
      this.reconnectTimer = setTimeout(() => this.open(), delay);
    };
  }

  private clearTimers(): void {
    if (this.pingTimer) { clearInterval(this.pingTimer); this.pingTimer = null; }
    if (this.reconnectTimer) { clearTimeout(this.reconnectTimer); this.reconnectTimer = null; }
  }
}
