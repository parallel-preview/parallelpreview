// agentLabel — the "who opened it" label on a box. The rules match control's boxes.NormalizeClientName,
// so older data (with version numbers, inconsistent case) also displays as the same name.
const KNOWN: Record<string, string> = {
  cubelvcliworker: 'ParallelPreview', parallelsandbox: 'ParallelPreview',
  claude: 'Claude', claudecode: 'Claude', claudeai: 'Claude',
  codex: 'Codex', openai: 'Codex', openaimcp: 'Codex', codexmcpclient: 'Codex',
  cursor: 'Cursor', gemini: 'Gemini', geminicli: 'Gemini',
};
export function agentLabel(clientName: string): string {
  const base = clientName.trim().split(/[/@]/)[0].trim();
  return KNOWN[base.toLowerCase().replace(/[-_ .]/g, '')] ?? base;
}
