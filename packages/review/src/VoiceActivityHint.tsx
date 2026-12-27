import type { VoiceActivity } from './voiceTypes';
import { useReviewTranslation } from './reviewI18n';

// VoiceActivityHint: "Recording" (a red dot, the same as on the finish button) or "Recognizing…". Text only appears once a
// sentence is finished, so without this hint there is no sign that audio is being captured while speaking or waiting for text.
export function VoiceActivityHint({ activity }: { activity: VoiceActivity }) {
  const { t } = useReviewTranslation();
  if (activity === 'idle') return null;
  return <span className="inline-flex shrink-0 items-center gap-1.5 text-muted-foreground" data-testid="voice-activity" data-activity={activity}>
    {activity === 'hearing' ? <span aria-hidden="true" className="size-2 shrink-0 animate-pulse rounded-full bg-red-400" data-testid="voice-activity-dot" />
      : <span aria-hidden="true" className="inline-block size-3 shrink-0 animate-spin rounded-full border-2 border-current border-r-transparent" />}
    {t(activity === 'hearing' ? 'voiceRecording' : 'voiceRecognizing')}
  </span>;
}
