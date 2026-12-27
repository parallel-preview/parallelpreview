import { useEffect, useState } from 'react';
import { api } from '../api/client';
import { useAuthStore } from '../stores/authStore';
import { reviewTokenFor } from './reviewAccess';
import { elapsedSeconds, parseEtime } from './time';
import type { BoxRunning } from '../api/types';

const REFRESH_MS = 4000;

// useBoxRunning — asks every 4 seconds what the box is running now (background jobs, the most CPU-hungry process, the agent's note).
export function useBoxRunning(boxId: string, enabled = true) {
  const memberToken = useAuthStore((s) => s.session?.token || '');
  const token = reviewTokenFor(boxId) || memberToken;
  const [running, setRunning] = useState<BoxRunning | null>(null);

  useEffect(() => {
    if (!token || !enabled) { setRunning(null); return; }
    let stop = false;
    const load = async () => {
      try {
        const res = await api.boxRunning(token, boxId);
        if (!stop) setRunning(res);
      } catch {
        if (!stop) setRunning(null);
      }
    };
    void load();
    const id = setInterval(load, REFRESH_MS);
    return () => {
      stop = true;
      clearInterval(id);
    };
  }, [boxId, token, enabled]);

  return running;
}

export interface CurrentWork {
  note: string;
  cmd: string;
  dir: string;
  // Seconds it has been running; null when unknown
  elapsedSec: number | null;
  cpu?: number;
  background: boolean;
}

// currentWork condenses what boxd returns into one line: what, in which project, for how long, how much CPU. null when nothing is running.
// The note and the time must come from the same thing: prefer the running foreground command, then a background job, and only when neither exists fall back to the most CPU-hungry process
// (with no note then, only the command itself). Never pair a finished step's note with how long some other process has been alive.
export function currentWork(running: BoxRunning | null): CurrentWork | null {
  if (!running) return null;
  const fg = running.foreground?.[0];
  const bg = running.background?.[0];
  const top = running.top?.[0];
  if (fg) {
    return { note: fg.note || '', cmd: fg.cmd, dir: dirOf(fg.cwd), elapsedSec: elapsedSeconds(fg.startedAt), cpu: top?.cpu, background: false };
  }
  if (bg) {
    return { note: bg.note || '', cmd: bg.cmd, dir: '', elapsedSec: elapsedSeconds(bg.startedAt), cpu: top?.cpu, background: true };
  }
  if (top) {
    return { note: '', cmd: top.cmd, dir: top.dir || '', elapsedSec: parseEtime(top.elapsed), cpu: top.cpu, background: false };
  }
  return null;
}

// dirOf takes the first level under /work as the project name, the same rule the box uses when reporting top.
function dirOf(cwd?: string): string {
  if (!cwd) return '';
  const rest = cwd.startsWith('/work/') ? cwd.slice('/work/'.length) : '';
  return rest.split('/')[0] || '';
}

// cpuBusy — converts the 1-minute load into whole-machine usage (%); null when the core count is unknown.
export function cpuBusy(running: BoxRunning | null): number | null {
  const cpus = running?.cpus || 0;
  if (!running || cpus <= 0) return null;
  return Math.min(100, Math.round((running.load1 / cpus) * 100));
}
