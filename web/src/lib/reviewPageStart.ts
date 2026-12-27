// Injected before the page's own code when the app's native WebView opens a product page (iOS WKUserScript
// atDocumentStart, Android addDocumentStartJavaScript).
// When the app goes to the background the system cuts the product page's connections. Products in a box mostly run a
// Vite dev server: as soon as its HMR connection (subprotocol vite-hmr) drops, Vite waits for the server and does a
// full location.reload(), so whatever the person was in the middle of is gone when they return to the app.
// This wraps only the vite-hmr socket: if the page went to the background while it was open and it then disconnects,
// the disconnect is not passed to Vite; it reconnects on its own when back in the foreground, and later hot updates
// work as usual. A disconnect while the page stayed in the foreground (the server really restarted), or 6 failed
// reconnect attempts, is passed to Vite as before, and Vite reloads.
export const REVIEW_PAGE_START = `(() => {
  if (window.top !== window || window.__psbxHmrResume) return;
  const Native = window.WebSocket;
  if (typeof Native !== 'function') return;
  window.__psbxHmrResume = true;
  const STATES = { CONNECTING: 0, OPEN: 1, CLOSING: 2, CLOSED: 3 };
  const RETRIES = 6;
  const live = new Set();
  const hidden = () => document.visibilityState === 'hidden';
  document.addEventListener('visibilitychange', () => {
    if (hidden()) { live.forEach((socket) => { socket.wasHidden = true; }); return; }
    // Still connected after returning to the foreground and not dropped within ten seconds means it was not cut; a
    // later drop is on the server side and handled the way Vite normally does.
    live.forEach((socket) => {
      const ws = socket.ws;
      setTimeout(() => { if (socket.ws === ws && socket.readyState === 1 && !hidden()) socket.wasHidden = false; }, 10000);
    });
  }, true);
  class HmrSocket extends EventTarget {
    constructor(url, protocols) {
      super();
      this.url = String(url); this.protocols = protocols;
      this.type = 'blob'; this.readyState = 0; this.protocol = ''; this.extensions = '';
      this.onopen = null; this.onmessage = null; this.onerror = null; this.onclose = null;
      this.ws = null; this.opened = false; this.closing = false; this.wasHidden = false; this.sawError = false; this.retries = 0;
      this.connect();
    }
    get bufferedAmount() { return this.ws ? this.ws.bufferedAmount : 0; }
    get binaryType() { return this.type; }
    set binaryType(value) { this.type = value; if (this.ws) this.ws.binaryType = value; }
    emit(event) {
      const handler = this['on' + event.type];
      if (typeof handler === 'function') handler.call(this, event);
      this.dispatchEvent(event);
    }
    connect() {
      const ws = new Native(this.url, this.protocols);
      ws.binaryType = this.type;
      this.ws = ws; this.sawError = false;
      ws.onopen = () => {
        this.readyState = 1; this.protocol = ws.protocol; this.extensions = ws.extensions;
        this.retries = 0; this.wasHidden = hidden();
        live.add(this);
        if (!this.opened) { this.opened = true; this.emit(new Event('open')); }
      };
      ws.onmessage = (event) => this.emit(new MessageEvent('message', { data: event.data, origin: event.origin }));
      ws.onerror = () => { this.sawError = true; };
      ws.onclose = (event) => {
        live.delete(this);
        if (this.ws !== ws) return;
        this.ws = null;
        if (this.opened && !this.closing && !event.wasClean && (this.wasHidden || hidden()) && this.retries < RETRIES) {
          this.readyState = 0;
          this.retries += 1;
          this.resume();
          return;
        }
        this.readyState = 3;
        if (this.sawError) this.emit(new Event('error'));
        this.emit(new CloseEvent('close', { code: event.code, reason: event.reason, wasClean: event.wasClean }));
      };
    }
    resume() {
      const delay = Math.min(8000, 500 * 2 ** (this.retries - 1));
      const later = () => setTimeout(() => { if (!this.closing) this.connect(); }, delay);
      if (!hidden()) { later(); return; }
      const shown = () => {
        if (hidden()) return;
        document.removeEventListener('visibilitychange', shown);
        later();
      };
      document.addEventListener('visibilitychange', shown);
    }
    send(data) {
      if (this.readyState === 0) throw new DOMException('Still in CONNECTING state.', 'InvalidStateError');
      if (this.ws && this.readyState === 1) this.ws.send(data);
    }
    close(code, reason) {
      if (this.closing || this.readyState === 3) return;
      this.closing = true; this.readyState = 2;
      if (this.ws) { this.ws.close(code, reason); return; }
      this.readyState = 3;
      this.emit(new CloseEvent('close', { code: 1000, reason: '', wasClean: true }));
    }
  }
  Object.assign(HmrSocket.prototype, STATES);
  function WebSocket(url, protocols) {
    if ([].concat(protocols === undefined ? [] : protocols).includes('vite-hmr')) return new HmrSocket(url, protocols);
    return protocols === undefined ? new Native(url) : new Native(url, protocols);
  }
  WebSocket.prototype = Native.prototype;
  Object.assign(WebSocket, STATES);
  window.WebSocket = WebSocket;
})();`;
