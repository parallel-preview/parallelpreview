// sandboxChatCall: which card a sandbox tool call in the conversation gets (components/chat/SandboxChatCard.tsx):
//   a handover (sandbox_review with what) gets that version's review card; asking the person to take over
//   (sandbox_takeover) gets that takeover's card, both being the list's cell (BoxCard);
//   opening a box, checking status, or declaring a service (sandbox_start / status / wire) with a URL gets the
//   "Cloud computer is ready" card.
// The tool result is JSON text from ParallelPreview, possibly followed by a note from the host app, so the whole text
// may not parse; fields are extracted directly.

export type SandboxChatCall =
  // later: the same box handed over a newer version later in the conversation (this one was superseded)
  | { kind: 'review'; boxId: string; reviewId: string; later: boolean }
  | { kind: 'takeover'; boxId: string; later: boolean }
  | { kind: 'preview'; boxId: string; url: string; stopped: boolean };

export function resultField(text: string, name: string): string {
  const m = text.match(new RegExp(`"${name}"\\s*:\\s*"((?:[^"\\\\]|\\\\.)*)"`));
  if (!m) return '';
  try {
    return JSON.parse(`"${m[1]}"`);
  } catch {
    return m[1];
  }
}

interface ToolCall { id?: string; tool_call_id?: string; name?: string; input?: unknown; arguments?: unknown; function?: { name?: string; arguments?: unknown } }
interface ChatMessage { role?: string; tool_calls?: ToolCall[]; toolCalls?: ToolCall[]; tool_call_id?: string; toolCallId?: string; content?: unknown }

function toolCallsOf(message: ChatMessage): ToolCall[] {
  const calls = message?.tool_calls || message?.toolCalls;
  return message?.role === 'assistant' && Array.isArray(calls) ? calls : [];
}

function sandboxCallInput(call: ToolCall): { method: string; args: Record<string, unknown> } | null {
  const name = call?.function?.name || call?.name || '';
  if ((name.split('__').pop() || name) !== 'sandbox') return null;
  const raw = call.function?.arguments ?? call.input ?? call.arguments ?? '{}';
  try {
    const parsed = (typeof raw === 'string' ? JSON.parse(raw || '{}') : raw || {}) as { method?: unknown; args?: Record<string, unknown> };
    return { method: `${parsed?.method || ''}`, args: parsed?.args || {} };
  } catch {
    return null;
  }
}

function resultOf(messages: ChatMessage[], callId: string): string | null {
  const m = messages.find((x) => x?.role === 'tool' && (x.tool_call_id ?? x.toolCallId) === callId);
  return typeof m?.content === 'string' ? m.content : null;
}

// Which methods were called on the same box after this call, and their results.
function laterCalls(messages: ChatMessage[], afterCallId: string, boxId: string): { method: string; args: Record<string, unknown>; result: string | null }[] {
  const out: { method: string; args: Record<string, unknown>; result: string | null }[] = [];
  let seen = false;
  for (const message of messages) {
    for (const call of toolCallsOf(message)) {
      const callId = call.id ?? call.tool_call_id ?? '';
      if (callId === afterCallId) {
        seen = true;
        continue;
      }
      if (!seen) continue;
      const input = sandboxCallInput(call);
      if (input && input.args?.id === boxId) out.push({ method: input.method, args: input.args, result: resultOf(messages, callId) });
    }
  }
  return out;
}

/**
 * method and args are the sandbox tool's { method, args }; resultText is undefined until the result arrives (a
 * handover waiting for a report can take a long time, so the card is drawn from the version the box is waiting on now).
 */
export function sandboxChatCall(method: string, args: Record<string, unknown>, resultText: string | undefined, callId: string, messages: ChatMessage[]): SandboxChatCall | null {
  const boxId = `${args?.id || ''}`;
  if (method === 'sandbox_review') {
    if (!args?.what || !boxId) return null;
    const later = laterCalls(messages, callId, boxId).some((c) => c.method === 'sandbox_review' && !!c.args?.what);
    return { kind: 'review', boxId, reviewId: resultText ? resultField(resultText, 'reviewId') : '', later };
  }
  if (method === 'sandbox_takeover') {
    if (!boxId || (resultText !== undefined && !resultField(resultText, 'takeoverUrl'))) return null;
    return { kind: 'takeover', boxId, later: laterCalls(messages, callId, boxId).some((c) => c.method === 'sandbox_takeover') };
  }
  if (!resultText || (method !== 'sandbox_start' && method !== 'sandbox_status' && method !== 'sandbox_wire')) return null;
  const id = method === 'sandbox_start' ? resultField(resultText, 'id') : boxId;
  const later = laterCalls(messages, callId, id);
  // A web service can be declared after the box opens; fill in the box card from webUrl in later results.
  let url = resultField(resultText, 'webUrl');
  if (method === 'sandbox_start') {
    for (const c of later) {
      if (c.result) url = resultField(c.result, 'webUrl') || url;
    }
  }
  if (!url || !id) return null;
  // When a box card already exists, status / wire only update that card.
  if (method !== 'sandbox_start') {
    const hasStart = messages.some((m) => toolCallsOf(m).some((c) =>
      sandboxCallInput(c)?.method === 'sandbox_start' && resultField(resultOf(messages, c.id ?? c.tool_call_id ?? '') || '', 'id') === id));
    if (hasStart) return null;
  }
  const stopped = later.some((c) => c.method === 'sandbox_stop' && c.result !== null);
  return { kind: 'preview', boxId: id, url, stopped };
}
