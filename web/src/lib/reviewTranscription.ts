import type { ReviewRecordingOptions } from '../shell';
import { logVoiceIssue } from './voice/realtimeTranscription';
import { editContext, polishAvailable, polishEnabled } from './voice/polish';
import { controlComplete, transcriptionConnect } from './voice/useVoiceDictation';

// What a review recording (startReviewRecording) connects to: speech goes to /v1/transcription with a one-minute token,
// and what was said is tidied up by POST /v1/ai/complete when a member is signed in and has not turned that off, with
// the box's name and what was said before as context.
export function reviewRecordingOptions(token: string, draftKey: string, reviewId?: string, boxName?: string): ReviewRecordingOptions {
  const polish = polishAvailable(token) && polishEnabled()
    ? { complete: controlComplete(token), context: ({ before }: { before: string }) => editContext({ window: boxName }, before) }
    : null;
  return { transcribe: transcriptionConnect(token), draftKey, reviewId, log: logVoiceIssue, polish };
}
