import { isEmbedded, openAppLink } from './platform';

// originLink: the box's "origin", the AI side that opened the box (the conversation in the host app that opened it).
// control records it from X-Psbx-Origin-Url when the box opens, and the list, single box and review page data carry
// originUrl; when present, the box page and review page title bars show a button back to it.
// Only cubelv:// (the only scheme the host app writes) up to 512 characters is accepted; anything else is neither
// shown nor opened, so the app cannot be made to open web pages or other schemes.

const ORIGIN_PROTOCOLS = new Set(['cubelv:']);
const ORIGIN_URL_MAX = 512;

export function originLink(url: string | null | undefined): string | null {
  const value = url?.trim();
  if (!value || value.length > ORIGIN_URL_MAX || /[\s\p{Cc}]/u.test(value)) return null;
  if (!/^[a-z][a-z0-9+.-]*:\/\/./i.test(value)) return null;
  let parsed: URL;
  try {
    parsed = new URL(value);
  } catch {
    return null;
  }
  return ORIGIN_PROTOCOLS.has(parsed.protocol.toLowerCase()) ? value : null;
}

// Not shown when embedded in an MCP host (claude.ai etc.): navigating to another app from an iframe is blocked, and
// it is not the account owner's own app screen.
export function visibleOriginLink(url: string | null | undefined, embedded: boolean = isEmbedded): string | null {
  return embedded ? null : originLink(url);
}

export function openOrigin(url: string): void {
  const link = originLink(url);
  if (link) openAppLink(link);
}
