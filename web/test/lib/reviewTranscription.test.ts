import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

// What a review recording connects to: /v1/transcription with a one-minute token (a design page without signing in gets
// that design's), and the model that tidies up what was said.
const tokens = vi.hoisted(() => ({ minted: 0 }));
vi.mock('../../src/api/client', () => ({ api: {
  transcriptionToken: vi.fn(async () => ({ token: `voice-${++tokens.minted}` })),
  designTranscriptionToken: vi.fn(async (designId: string) => ({ token: `design-${designId}` })),
} }));
vi.mock('../../src/lib/voice/realtimeTranscription', () => ({ logVoiceIssue: () => {} }));
vi.mock('../../src/lib/voice/polish', () => ({ editContext: () => ({}), polishAvailable: () => true, polishEnabled: () => true }));

const load = async () => { vi.resetModules(); return import('../../src/lib/reviewTranscription'); };

describe('review recording transcription', () => {
  beforeEach(() => {
    tokens.minted = 0;
    vi.stubGlobal('localStorage', { getItem: () => null });
  });
  afterEach(() => { vi.unstubAllGlobals(); });

  it('gives where to connect and what tidies up the text', async () => {
    const { reviewRecordingOptions } = await load();
    const options = reviewRecordingOptions('session', 'draft', 'rv1', 'Box');
    expect(options.polish).toEqual({ complete: expect.any(Function), context: expect.any(Function) });
    expect(await options.transcribe()).toMatch(/\/v1\/transcription\?t=voice-1$/);
  });

  it('dictates on a design page without signing in through that design\'s voice token', async () => {
    const { transcriptionConnect } = await import('../../src/lib/voice/useVoiceDictation');
    expect(await transcriptionConnect('', 'dsg_abc')()).toMatch(/\/v1\/transcription\?t=design-dsg_abc$/);
    // Members still use their own account's token
    expect(await transcriptionConnect('session', 'dsg_abc')()).toMatch(/\/v1\/transcription\?t=voice-1$/);
  });
});
