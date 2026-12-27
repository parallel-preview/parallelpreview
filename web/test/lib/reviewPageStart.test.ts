// @vitest-environment jsdom
// The script injected at the start of the product page: this only checks how the connection is wired. End-to-end runs with a real Vite 4 dev server and Chromium are separate.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { REVIEW_PAGE_START } from '../../src/lib/reviewPageStart';

class FakeSocket extends EventTarget {
  static all: FakeSocket[] = [];
  readyState = 0;
  binaryType = 'blob';
  protocol = '';
  extensions = '';
  bufferedAmount = 0;
  sent: unknown[] = [];
  onopen: ((event: Event) => void) | null = null;
  onmessage: ((event: MessageEvent) => void) | null = null;
  onerror: ((event: Event) => void) | null = null;
  onclose: ((event: CloseEvent) => void) | null = null;
  constructor(readonly url: string, readonly protocols?: string | string[]) {
    super();
    FakeSocket.all.push(this);
  }
  send(data: unknown) { this.sent.push(data); }
  close() { this.drop(true); }
  open() { this.readyState = 1; this.protocol = 'vite-hmr'; this.onopen?.(new Event('open')); }
  message(data: string) { this.onmessage?.(new MessageEvent('message', { data })); }
  // Cut off by the server or the system: wasClean false, preceded by an error.
  drop(wasClean = false) {
    this.readyState = 3;
    if (!wasClean) this.onerror?.(new Event('error'));
    this.onclose?.(new CloseEvent('close', { code: wasClean ? 1000 : 1006, wasClean }));
  }
}

let state: DocumentVisibilityState = 'visible';
const visibility = (value: DocumentVisibilityState) => {
  state = value;
  document.dispatchEvent(new Event('visibilitychange'));
};
const install = () => {
  (window as unknown as { WebSocket: unknown }).WebSocket = FakeSocket;
  delete (window as unknown as { __psbxHmrResume?: boolean }).__psbxHmrResume;
  // The start of the product page: run as a script, the same as the native shell does.
  new Function(REVIEW_PAGE_START)();
};
const viteSocket = () => {
  const socket = new window.WebSocket('wss://box.example/?token=x', 'vite-hmr');
  const seen: string[] = [];
  socket.addEventListener('open', () => seen.push('open'));
  socket.addEventListener('message', (event) => seen.push(`message:${(event as MessageEvent).data}`));
  socket.addEventListener('error', () => seen.push('error'));
  socket.addEventListener('close', (event) => seen.push(`close:${(event as CloseEvent).wasClean}`));
  return { socket, seen, native: () => FakeSocket.all[FakeSocket.all.length - 1] };
};

beforeEach(() => {
  vi.useFakeTimers();
  FakeSocket.all = [];
  state = 'visible';
  vi.spyOn(document, 'visibilityState', 'get').mockImplementation(() => state);
  install();
});
afterEach(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
});

describe('review page start script', () => {
  it('leaves other WebSockets alone', () => {
    const socket = new window.WebSocket('wss://api.example/live');
    expect(socket).toBeInstanceOf(FakeSocket);
    expect(socket).toBeInstanceOf(window.WebSocket);
    expect(window.WebSocket.OPEN).toBe(1);
  });

  it('reconnects the Vite socket cut while the app was in the background instead of letting Vite reload', () => {
    const { socket, seen, native } = viteSocket();
    const first = native();
    first.open();
    first.message('a');
    visibility('hidden');
    first.drop();
    // No reconnecting in the background, and Vite never sees the disconnect.
    vi.advanceTimersByTime(30_000);
    expect(FakeSocket.all).toHaveLength(1);
    expect(seen).toEqual(['open', 'message:a']);
    expect(socket.readyState).toBe(0);
    visibility('visible');
    vi.advanceTimersByTime(500);
    expect(FakeSocket.all).toHaveLength(2);
    const second = native();
    expect(second.url).toBe('wss://box.example/?token=x');
    second.open();
    second.message('b');
    socket.send('ping');
    expect(second.sent).toEqual(['ping']);
    expect(socket.readyState).toBe(socket.OPEN);
    expect(seen).toEqual(['open', 'message:a', 'message:b']);
  });

  it('also reconnects when the cut only shows up after the app is back', () => {
    const { seen, native } = viteSocket();
    native().open();
    visibility('hidden');
    visibility('visible');
    native().drop();
    vi.advanceTimersByTime(500);
    native().open();
    expect(FakeSocket.all).toHaveLength(2);
    expect(seen).toEqual(['open']);
  });

  it('hands a disconnect to Vite when the page never left the foreground', () => {
    const { seen, native } = viteSocket();
    native().open();
    native().drop();
    vi.advanceTimersByTime(30_000);
    expect(FakeSocket.all).toHaveLength(1);
    expect(seen).toEqual(['open', 'error', 'close:false']);
  });

  it('treats a socket that stayed up for 10 seconds after coming back as never cut', () => {
    const { seen, native } = viteSocket();
    native().open();
    visibility('hidden');
    visibility('visible');
    vi.advanceTimersByTime(10_000);
    native().drop();
    vi.advanceTimersByTime(30_000);
    expect(FakeSocket.all).toHaveLength(1);
    expect(seen).toEqual(['open', 'error', 'close:false']);
  });

  it('gives the disconnect to Vite after six failed reconnects', () => {
    const { seen, native } = viteSocket();
    native().open();
    visibility('hidden');
    native().drop();
    visibility('visible');
    for (let attempt = 0; attempt < 6; attempt += 1) {
      vi.advanceTimersByTime(8000);
      native().drop();
    }
    expect(FakeSocket.all).toHaveLength(7);
    expect(seen).toEqual(['open', 'error', 'close:false']);
  });

  it('does not reconnect a socket the page closed itself', () => {
    const { socket, seen, native } = viteSocket();
    native().open();
    visibility('hidden');
    socket.close();
    vi.advanceTimersByTime(30_000);
    expect(FakeSocket.all).toHaveLength(1);
    expect(seen).toEqual(['open', 'close:true']);
  });
});
