export function elapsedSeconds(sinceIso: string, now: number = Date.now()): number {
  const since = Date.parse(sinceIso);
  if (Number.isNaN(since)) return 0;
  return Math.max(0, Math.floor((now - since) / 1000));
}

// How long something has waited: seconds under 60s, minutes under 60min, otherwise hours + minutes.
export function formatElapsed(totalSeconds: number, t: (key: string, opts?: Record<string, unknown>) => string): string {
  if (totalSeconds < 60) return t('elapsedSeconds', { count: totalSeconds });
  const minutes = Math.floor(totalSeconds / 60);
  if (minutes < 60) return t('elapsedMinutes', { count: minutes });
  const hours = Math.floor(minutes / 60);
  return t('elapsedHours', { hours, minutes: minutes % 60 });
}

// formatDuration: length of a piece of work: seconds under a minute, minutes and seconds under an hour, hours and minutes beyond that.
// Shared by finished actions on the timeline and the step still running, so the format matches.
export function formatDuration(totalSeconds: number, t: (key: string, opts?: Record<string, unknown>) => string): string {
  const sec = Math.max(0, Math.round(totalSeconds));
  if (sec < 60) return t('timelineTook', { sec });
  if (sec < 3600) return t('timelineTookMinutes', { min: Math.floor(sec / 60), sec: sec % 60 });
  return t('elapsedHours', { hours: Math.floor(sec / 3600), minutes: Math.floor((sec % 3600) / 60) });
}

// parseEtime: ps etime ([[dd-]hh:]mm:ss) to seconds; null if unparseable.
export function parseEtime(etime: string): number | null {
  const m = /^(?:(\d+)-)?(?:(\d+):)?(\d+):(\d+)$/.exec(etime.trim());
  if (!m) return null;
  const [, days, hours, minutes, seconds] = m;
  return Number(days || 0) * 86400 + Number(hours || 0) * 3600 + Number(minutes) * 60 + Number(seconds);
}

const localClock = new Intl.DateTimeFormat('en-GB', { hour: '2-digit', minute: '2-digit', hourCycle: 'h23' });

// formatClock: hours:minutes on the timeline, 24-hour; the server sends UTC, shown in this device's time zone (timeZone can override).
export function formatClock(iso: string, timeZone?: string): string {
  const ts = Date.parse(iso);
  if (Number.isNaN(ts)) return '';
  const format = timeZone ? new Intl.DateTimeFormat('en-GB', { hour: '2-digit', minute: '2-digit', hourCycle: 'h23', timeZone }) : localClock;
  return format.format(ts);
}

export function formatDateTime(iso: string, locale: string): string {
  const ts = Date.parse(iso);
  if (Number.isNaN(ts)) return '';
  return new Intl.DateTimeFormat(locale, { dateStyle: 'medium', timeStyle: 'short' }).format(ts);
}

export function formatDate(iso: string, locale: string): string {
  const ts = Date.parse(iso);
  if (Number.isNaN(ts)) return '';
  return new Intl.DateTimeFormat(locale, { dateStyle: 'medium' }).format(ts);
}

export function formatCredits(credits: number, locale: string): string {
  return new Intl.NumberFormat(locale, { maximumFractionDigits: 0 }).format(credits);
}

// Relative time ("3 minutes ago", "yesterday"): under a minute is "now", a week or more shows the date.
export function formatTimeAgo(iso: string, locale: string, now: number = Date.now()): string {
  const ts = Date.parse(iso);
  if (Number.isNaN(ts)) return '';
  const seconds = Math.max(0, Math.round((now - ts) / 1000));
  const rtf = new Intl.RelativeTimeFormat(locale, { numeric: 'auto' });
  if (seconds < 60) return rtf.format(0, 'second');
  const minutes = Math.floor(seconds / 60);
  if (minutes < 60) return rtf.format(-minutes, 'minute');
  const hours = Math.floor(minutes / 60);
  if (hours < 24) return rtf.format(-hours, 'hour');
  const days = Math.floor(hours / 24);
  if (days < 7) return rtf.format(-days, 'day');
  return formatDate(iso, locale);
}
