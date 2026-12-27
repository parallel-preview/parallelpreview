// The receipt and the line before sending: AIs whose feedback returns through a feedback card in the conversation (ChatGPT, Claude on the web) get a URL to open;
// for the others it only names the conversation it returns to.
import { describe, expect, it } from 'vitest';
import { conversationUrl, sendWhereKey } from '../../src/lib/conversationApps';

describe('conversation url', () => {
  it('opens ChatGPT and Claude on the web and nothing for Codex or a client it does not know', () => {
    expect(conversationUrl('chatgpt')).toBe('https://chatgpt.com/');
    expect(conversationUrl('claude')).toBe('https://claude.ai/');
    expect(conversationUrl('codex')).toBeUndefined();
    expect(conversationUrl('toffu')).toBeUndefined();
  });
});

describe('send hint', () => {
  it('says the open conversation takes it in for card clients, and otherwise where it goes back to', () => {
    expect(sendWhereKey('chatgpt')).toBe('reviewSendWhereCard');
    expect(sendWhereKey('claude')).toBe('reviewSendWhereCard');
    expect(sendWhereKey('codex')).toBe('reviewSendWhere');
    expect(sendWhereKey('toffu')).toBe('reviewSendWhere');
  });
});
