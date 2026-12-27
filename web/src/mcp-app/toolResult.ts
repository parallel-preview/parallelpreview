// sandbox_takeover / sandbox_status tool result -> takeover target (box id and token).
// structuredContent.takeoverUrl first; otherwise extract a /box/<id>?t=<token> URL from the text content.

export interface TakeoverTarget {
  boxId: string;
  token: string;
  takeoverUrl: string;
}

const TAKEOVER_URL_PATTERN = /https?:\/\/[^\s"'<>]+\/box\/[A-Za-z0-9_-]+\?t=[A-Za-z0-9_.~-]+/;

export function parseTakeoverUrl(takeoverUrl: string): TakeoverTarget | null {
  let url: URL;
  try {
    url = new URL(takeoverUrl);
  } catch {
    return null;
  }
  const match = url.pathname.match(/\/box\/([A-Za-z0-9_-]+)\/?$/);
  const token = url.searchParams.get('t');
  if (!match || !token) return null;
  return { boxId: match[1], token, takeoverUrl };
}

interface ToolResultLike {
  structuredContent?: unknown;
  content?: Array<{ type?: string; text?: string }>;
}

function findUrlIn(value: unknown, depth = 0): string | null {
  if (depth > 4 || value === null || value === undefined) return null;
  if (typeof value === 'string') {
    if (parseTakeoverUrl(value)) return value;
    const match = value.match(TAKEOVER_URL_PATTERN);
    return match ? match[0] : null;
  }
  if (Array.isArray(value)) {
    for (const item of value) {
      const found = findUrlIn(item, depth + 1);
      if (found) return found;
    }
    return null;
  }
  if (typeof value === 'object') {
    const record = value as Record<string, unknown>;
    if (typeof record.takeoverUrl === 'string' && parseTakeoverUrl(record.takeoverUrl)) return record.takeoverUrl;
    for (const item of Object.values(record)) {
      const found = findUrlIn(item, depth + 1);
      if (found) return found;
    }
  }
  return null;
}

export function takeoverTargetFromToolResult(result: ToolResultLike): TakeoverTarget | null {
  const fromStructured = findUrlIn(result.structuredContent);
  if (fromStructured) return parseTakeoverUrl(fromStructured);
  for (const block of result.content || []) {
    if (block.type === 'text' && typeof block.text === 'string') {
      const found = findUrlIn(block.text);
      if (found) return parseTakeoverUrl(found);
    }
  }
  return null;
}

// sandbox_takeover's tool input (ui/notifications/tool-input) has only id and note; the token has to be fetched with sandbox_status.
export function boxIdFromToolInput(args: Record<string, unknown> | undefined): string | null {
  const id = args?.id;
  if (typeof id !== 'string' || !/^[A-Za-z0-9_-]+$/.test(id)) return null;
  return id;
}
