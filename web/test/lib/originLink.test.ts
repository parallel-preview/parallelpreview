import { beforeEach, describe, expect, it, vi } from 'vitest';

const { openAppLink } = vi.hoisted(() => ({ openAppLink: vi.fn() }));
vi.mock('../../src/lib/platform', () => ({ isEmbedded: false, openAppLink }));

import { openOrigin, originLink, visibleOriginLink } from '../../src/lib/originLink';

// "Back to the conversation": the originUrl from control is accepted only as cubelv:// (the scheme the host app writes); anything else is neither shown nor opened.
describe('originLink', () => {
  beforeEach(() => openAppLink.mockReset());

  it('accepts a conversation link from the host app', () => {
    expect(originLink('cubelv://session/sess-1?agent=agent-1')).toBe('cubelv://session/sess-1?agent=agent-1');
    expect(originLink('cubelv://session/sess-1')).toBe('cubelv://session/sess-1');
    expect(originLink('  cubelv://session/sess-3 ')).toBe('cubelv://session/sess-3');
  });

  it('treats other schemes, overlong links, links with whitespace and empty links as missing', () => {
    for (const url of [
      undefined, null, '', 'https://example.com/session/1', 'other://session/sess-2', 'javascript://alert(1)', 'file:///etc/passwd', 'vscode://file/x',
      'cubelv://', 'cubelv:session/1', 'cubelv://session/a b', 'cubelv://session/1\nx', `cubelv://session/${'a'.repeat(512)}`,
    ]) {
      expect(originLink(url), String(url)).toBeNull();
    }
  });

  it('shows no button when embedded in an MCP host', () => {
    expect(visibleOriginLink('cubelv://session/sess-1', true)).toBeNull();
    expect(visibleOriginLink('cubelv://session/sess-1', false)).toBe('cubelv://session/sess-1');
  });

  it('pressing it hands the app link to the platform to open; invalid links are not opened', () => {
    openOrigin('cubelv://session/sess-1?agent=agent-1');
    expect(openAppLink).toHaveBeenCalledWith('cubelv://session/sess-1?agent=agent-1');
    openOrigin('https://evil.example.com');
    expect(openAppLink).toHaveBeenCalledTimes(1);
  });
});
