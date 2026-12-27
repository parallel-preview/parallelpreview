import { create } from 'zustand';
import { APP_URL_BASE, endpoints } from '../config/api';
import { api } from '../api/client';
import { boxPath } from '../lib/router';
import type { Takeover, TakeoversServerMessage } from '../api/types';

export type ListConnection = 'idle' | 'connecting' | 'open' | 'closed' | 'unauthorized';

interface TakeoverListState {
  takeovers: Takeover[];
  connection: ListConnection;
  connect: (token: string) => void;
  disconnect: () => void;
  applyMessage: (message: TakeoversServerMessage) => void;
}

const PING_MS = 30000;
const RECONNECT_BASE_MS = 1000;
const RECONNECT_MAX_MS = 15000;

let socket: WebSocket | null = null;
let currentToken: string | null = null;
let reconnectTimer: ReturnType<typeof setTimeout> | null = null;
let pingTimer: ReturnType<typeof setInterval> | null = null;
let attempts = 0;

function sortTakeovers(list: Takeover[]): Takeover[] {
  return [...list]
    .filter((t) => t.status === 'waiting' || t.status === 'active')
    .sort((a, b) => Date.parse(b.requestedAt) - Date.parse(a.requestedAt));
}

export function reduceTakeovers(current: Takeover[], message: TakeoversServerMessage): Takeover[] {
  switch (message.type) {
    case 'snapshot':
      return sortTakeovers(message.takeovers);
    case 'takeover_requested':
    case 'takeover_updated': {
      const others = current.filter((t) => t.id !== message.takeover.id);
      return sortTakeovers([...others, message.takeover]);
    }
    case 'takeover_returned':
    case 'takeover_expired':
      return current.filter((t) => t.id !== message.id);
    default:
      return current;
  }
}

function clearTimers(): void {
  if (pingTimer) { clearInterval(pingTimer); pingTimer = null; }
  if (reconnectTimer) { clearTimeout(reconnectTimer); reconnectTimer = null; }
}

export const useTakeoverStore = create<TakeoverListState>((set, get) => ({
  takeovers: [],
  connection: 'idle',
  applyMessage: (message) => {
    if (message.type === 'error') {
      if (message.code === 'unauthorized') {
        get().disconnect();
        set({ connection: 'unauthorized' });
      }
      return;
    }
    set({ takeovers: reduceTakeovers(get().takeovers, message) });
  },
  connect: (token) => {
    if (currentToken === token && socket && (socket.readyState === WebSocket.OPEN || socket.readyState === WebSocket.CONNECTING)) return;
    get().disconnect();
    currentToken = token;
    const open = () => {
      if (currentToken !== token) return;
      set({ connection: 'connecting' });
      const ws = new WebSocket(endpoints.takeoversWs);
      socket = ws;
      ws.onopen = () => {
        attempts = 0;
        ws.send(JSON.stringify({ type: 'auth', token }));
        set({ connection: 'open' });
        pingTimer = setInterval(() => {
          if (ws.readyState === WebSocket.OPEN) ws.send(JSON.stringify({ type: 'ping' }));
        }, PING_MS);
      };
      ws.onmessage = (event) => {
        let message: TakeoversServerMessage;
        try {
          message = JSON.parse(String(event.data));
        } catch {
          return;
        }
        get().applyMessage(message);
      };
      ws.onclose = () => {
        if (pingTimer) { clearInterval(pingTimer); pingTimer = null; }
        if (socket === ws) socket = null;
        if (currentToken !== token || get().connection === 'unauthorized') return;
        set({ connection: 'closed' });
        attempts += 1;
        const delay = Math.min(RECONNECT_MAX_MS, RECONNECT_BASE_MS * 2 ** Math.min(attempts, 4));
        reconnectTimer = setTimeout(open, delay);
      };
      ws.onerror = () => {};
    };
    open();
  },
  disconnect: () => {
    clearTimers();
    currentToken = null;
    attempts = 0;
    if (socket) {
      const ws = socket;
      socket = null;
      ws.onclose = null;
      try { ws.close(); } catch { /* ignore */ }
    }
    set({ connection: 'idle', takeovers: [] });
  },
}));

export function takeoverTokenFromUrl(takeoverUrl: string): { boxId: string; token: string } | null {
  try {
    // Server links are absolute; takeOverPath returns a relative in-app route.
    const url = new URL(takeoverUrl, APP_URL_BASE);
    const match = url.pathname.match(/\/box\/([A-Za-z0-9_-]+)\/?$/);
    if (!match) return null;
    return { boxId: match[1], token: url.searchParams.get('t') || '' };
  } catch {
    return null;
  }
}

// agentRequests: takeovers the agent asked for with sandbox_takeover; takeovers the person started in the app don't count as "waiting for you".
export function agentRequests(list: Takeover[]): Takeover[] {
  return list.filter((t) => !t.byHuman);
}

// takeOverPath: where the Take over button goes: reuse the box's open takeover if there is one, otherwise start a new one.
export async function takeOverPath(sessionToken: string, boxId: string, open: Takeover[]): Promise<string | null> {
  const existing = open.find((t) => t.boxId === boxId);
  const url = existing ? existing.takeoverUrl : (await api.startTakeover(sessionToken, boxId, '')).takeover.takeoverUrl;
  const target = takeoverTokenFromUrl(url);
  return target ? boxPath(target.boxId, target.token) : null;
}
