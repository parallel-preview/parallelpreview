import type { InputMessage } from '../api/types';
import { isFinalCloseCode } from './screencast';

export type InputChannelState = 'connecting' | 'open' | 'closed';

const RECONNECT_BASE_MS = 500;
const RECONNECT_MAX_MS = 8000;
const QUEUE_LIMIT = 200;

// Upstream: mouse and keyboard use their own WebSocket (/v1/boxes/{id}/input?t=).
// While connecting, click / key / text / wheel are queued; move is sent only when connected, since movement during a
// disconnect is meaningless.
export class InputChannel {
  private ws: WebSocket | null = null;
  private stopped = false;
  private attempts = 0;
  private queue: InputMessage[] = [];
  private reconnectTimer: ReturnType<typeof setTimeout> | null = null;
  state: InputChannelState = 'closed';

  constructor(private readonly url: string, private readonly onState?: (state: InputChannelState) => void) {}

  start(): void {
    this.stopped = false;
    this.open();
  }

  stop(): void {
    this.stopped = true;
    if (this.reconnectTimer) { clearTimeout(this.reconnectTimer); this.reconnectTimer = null; }
    if (this.ws) {
      const ws = this.ws;
      this.ws = null;
      ws.onclose = null;
      try { ws.close(1000, 'client closed'); } catch { /* ignore */ }
    }
    this.queue = [];
    this.setState('closed');
  }

  send(message: InputMessage): boolean {
    if (this.ws && this.ws.readyState === WebSocket.OPEN) {
      this.ws.send(JSON.stringify(message));
      return true;
    }
    if (message.kind === 'move') return false;
    if (this.queue.length >= QUEUE_LIMIT) this.queue.shift();
    this.queue.push(message);
    return false;
  }

  private setState(state: InputChannelState): void {
    if (this.state === state) return;
    this.state = state;
    this.onState?.(state);
  }

  private open(): void {
    if (this.stopped) return;
    this.setState('connecting');
    const ws = new WebSocket(this.url);
    this.ws = ws;
    ws.onopen = () => {
      this.attempts = 0;
      this.setState('open');
      const pending = this.queue;
      this.queue = [];
      for (const message of pending) ws.send(JSON.stringify(message));
    };
    ws.onerror = () => {};
    ws.onclose = (event) => {
      if (this.ws === ws) this.ws = null;
      this.setState('closed');
      if (this.stopped || isFinalCloseCode(event.code)) return;
      this.attempts += 1;
      const delay = Math.min(RECONNECT_MAX_MS, RECONNECT_BASE_MS * 2 ** Math.min(this.attempts, 4));
      this.reconnectTimer = setTimeout(() => this.open(), delay);
    };
  }
}
