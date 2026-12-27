import { useRef } from 'react';
import { useTranslation } from '../../i18n/react';
import type { SentReport } from '../../api/types';
import { recordingTime } from '../../shell';
import { videoPreviewUrl } from '../../host/media';
import { MediaDownloadButton } from './MediaDownloadButton';
import { SaidToProductTag } from './ReviewTalkSwitch';
import { useMediaPlaybackUrl } from '../../lib/useMediaPlaybackUrl';

function ReplayNote({ failed = false }: { failed?: boolean }) {
  const { t } = useTranslation();
  return <>{t(failed ? 'reviewReplayFailed' : 'reviewReplayRendering')}</>;
}

function SentRecording({ recording, files }: { recording: SentReport['recordings'][number]; files: SentReport['files'] }) {
  const video = useRef<HTMLVideoElement>(null);
  const latestUrl = recording.video ? files?.[recording.video]?.url : undefined;
  const url = useMediaPlaybackUrl(`${recording.id}:${recording.video}`, latestUrl);
  return <div className="flex flex-col gap-2 rounded-xl bg-muted p-3" data-testid="sent-recording">
    {latestUrl && <MediaDownloadButton source={latestUrl} name={`parallelpreview-recording-${recording.id}`} kind="video" contentType={files?.[recording.video!]?.contentType} />}
    {url && <video ref={video} src={videoPreviewUrl(url)} controls playsInline preload="metadata" className="max-h-[50dvh] w-full rounded-lg object-contain" />}
    {!url && recording.replay && recording.replayVideo && <p className="text-xs text-muted-foreground" role="status" data-testid="sent-recording-replay"><ReplayNote failed={recording.replayVideo === 'failed'} /></p>}
    {recording.audio && files?.[recording.audio]?.url && !(url && recording.videoHasAudio) && <audio src={files[recording.audio].url} controls className="max-w-full" />}
    {recording.audio && files?.[recording.audio]?.url && !(url && recording.videoHasAudio) && <MediaDownloadButton source={files[recording.audio].url} name={`parallelpreview-audio-${recording.id}`} kind="audio" contentType={files[recording.audio].contentType} />}
    {recording.transcript?.map((segment, index) => <button type="button" key={index} className="flex items-start gap-3 rounded-lg p-2 text-left text-sm hover:bg-background/60" onClick={() => {
      if (video.current) { video.current.currentTime = segment.startMs / 1000; void video.current.play().catch(() => {}); }
    }}>
      <span className="w-12 shrink-0 font-mono tabular-nums text-muted-foreground">{recordingTime(segment.startMs)}</span>
      <span className="min-w-0 whitespace-pre-wrap break-words">{segment.to === 'product' && <SaidToProductTag />}{segment.text}</span>
    </button>)}
  </div>;
}

export function SentReportContent({ report }: { report: SentReport }) {
  return <div className="flex flex-col gap-3" data-testid="sent-report-content">
    {report.notes?.map((note) => <div key={note.id} className="flex flex-col gap-2 rounded-xl bg-muted p-3">
      {note.image && report.files?.[note.image]?.url && <img src={report.files[note.image].url} alt="" className="max-h-[60dvh] w-full rounded-lg object-contain" />}
      {note.image && report.files?.[note.image]?.url && <MediaDownloadButton source={report.files[note.image].url} name={`parallelpreview-screenshot-${note.id}`} kind="image" contentType={report.files[note.image].contentType} />}
      <p className="whitespace-pre-wrap break-words text-sm">{note.text}</p>
      {note.source?.seconds != null && <span className="font-mono text-xs text-muted-foreground">{recordingTime(note.source.seconds * 1000)}</span>}
      {note.audio && report.files?.[note.audio]?.url && <audio src={report.files[note.audio].url} controls className="max-w-full" />}
      {note.audio && report.files?.[note.audio]?.url && <MediaDownloadButton source={report.files[note.audio].url} name={`parallelpreview-audio-${note.id}`} kind="audio" contentType={report.files[note.audio].contentType} />}
    </div>)}
    {report.recordings?.map((recording) => <SentRecording key={recording.id} recording={recording} files={report.files} />)}
  </div>;
}
