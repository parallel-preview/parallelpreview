// conversationApps: the AI conversations that feedback returns to and that we can name; any other client is just
// "AI". ChatGPT and Claude on the web send feedback back through the feedback card in the conversation, which can
// only send while that conversation is open, so the button on the receipt opens their website.
// Codex feedback does not depend on someone opening the conversation, so it has no URL.
export const conversationApps: Record<string, { name: string; url?: string }> = {
  chatgpt: { name: 'ChatGPT', url: 'https://chatgpt.com/' },
  claude: { name: 'Claude', url: 'https://claude.ai/' },
  codex: { name: 'Codex' },
};

// conversationUrl: the URL the receipt's "Open ChatGPT" button opens; no URL means no button.
export function conversationUrl(client: string): string | undefined {
  return conversationApps[client]?.url;
}

// sendWhereKey: which string to use for the line before sending (where the feedback goes once sent): clients that
// rely on the feedback card say it is sent in while the conversation is open; the others just name the conversation.
export function sendWhereKey(client: string): 'reviewSendWhereCard' | 'reviewSendWhere' {
  return conversationUrl(client) ? 'reviewSendWhereCard' : 'reviewSendWhere';
}
