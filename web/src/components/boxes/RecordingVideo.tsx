import { useEffect, useRef, useState, type RefObject, type SyntheticEvent } from 'react';
import { useTranslation } from '../../i18n/react';
import { videoPreviewUrl } from '../../host/media';
import { reportError } from '../../lib/clientLog';
import { Button } from '../../shell';
import { LoadingSpinner } from '../common/LoadingSpinner';
import { recordingVideoSource } from '../../lib/recordingVideoSource';

// When a recording is opened right after it was made, iOS may take a dozen seconds or more before it can read it (writing the temp file can fail the first few times):
// retry a few more rounds before showing a failure, about 30 seconds in total.
const RETRY_DELAYS = [500, 1500, 3000, 5000, 8000, 12000];
const LOAD_TIMEOUT_MS = 15_000;

// WebKit may not be able to read a local recording right after it ends. Show the loader while preparing, retrying and buffering,
// and only let go once the first frame can actually play; events from a stale source must not overwrite the state of a newer attempt.
export function RecordingVideo({ blob, videoRef }: { blob: Blob; videoRef?: RefObject<HTMLVideoElement | null> }) {
  const { t } = useTranslation();
  const [load, setLoad] = useState(0);
  const [source, setSource] = useState<{ blob: Blob; url: string; generation: number } | null>(null);
  const [phase, setPhase] = useState<'ok' | 'loading' | 'failed'>('loading');
  const generation = useRef(0), failures = useRef(0);
  const mediaRef = useRef<HTMLVideoElement | null>(null);
  const resume = useRef<{ seconds: number; playing: boolean } | null>(null);
  const currentBlob = useRef(blob);
  const retryTimer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  const timeout = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  const retry = useRef<(reason: string) => void>(() => {});
  useEffect(() => { failures.current = 0; resume.current = null; }, [blob]);
  useEffect(() => {
    let active = true, dispose: (() => void | Promise<void>) | undefined;
    const current = ++generation.current;
    currentBlob.current = blob;
    setSource(null); setPhase('loading');
    const retryLoad = (reason: string) => {
      if (!active || retryTimer.current !== undefined) return;
      clearTimeout(timeout.current);
      if (!resume.current && mediaRef.current) resume.current = { seconds: mediaRef.current.currentTime, playing: !mediaRef.current.paused };
      reportError(`[review-recording] preview ${reason} attempt=${failures.current + 1} size=${blob.size} type=${blob.type}`);
      const delay = RETRY_DELAYS[failures.current++];
      if (delay === undefined) { setPhase('failed'); return; }
      setPhase('loading');
      retryTimer.current = setTimeout(() => {
        retryTimer.current = undefined;
        if (active) setLoad((value) => value + 1);
      }, delay);
    };
    retry.current = retryLoad;
    timeout.current = setTimeout(() => retryLoad('load timed out'), LOAD_TIMEOUT_MS);
    void recordingVideoSource(blob).then((value) => {
      dispose = value.dispose;
      if (!active) { void dispose(); return; }
      setSource({ blob, url: value.url, generation: current });
    }).catch((error) => retryLoad(`source ${error instanceof Error ? `${error.name} ${error.message}` : String(error)}`));
    return () => {
      active = false;
      clearTimeout(timeout.current); clearTimeout(retryTimer.current);
      timeout.current = undefined; retryTimer.current = undefined;
      void dispose?.();
    };
  }, [blob, load]);
  const isCurrent = (media: HTMLVideoElement) => media.isConnected && source?.blob === blob && source.generation === generation.current;
  const ready = (event: SyntheticEvent<HTMLVideoElement>) => {
    const media = event.currentTarget;
    if (!isCurrent(media) || media.error || media.readyState < HTMLMediaElement.HAVE_CURRENT_DATA) return;
    clearTimeout(timeout.current); clearTimeout(retryTimer.current);
    timeout.current = undefined; retryTimer.current = undefined;
    const position = resume.current;
    resume.current = null;
    if (position) {
      media.currentTime = Number.isFinite(media.duration) ? Math.min(position.seconds, media.duration) : position.seconds;
      if (position.playing) void media.play().catch(() => {});
    }
    setPhase('ok');
  };
  const waiting = (event: SyntheticEvent<HTMLVideoElement>) => {
    if (!isCurrent(event.currentTarget) || event.currentTarget.error) return;
    setPhase('loading');
    if (timeout.current === undefined) timeout.current = setTimeout(() => retry.current('buffer timed out'), LOAD_TIMEOUT_MS);
  };
  const failed = (event: SyntheticEvent<HTMLVideoElement>) => {
    const media = event.currentTarget;
    if (isCurrent(media)) retry.current(`error code=${media.error?.code ?? 'none'} network=${media.networkState}`);
  };
  const url = source?.blob === blob ? source.url : '';
  const shownPhase = currentBlob.current === blob ? phase : 'loading';
  // Show the compact retry row only when a reload really failed; don't report "still processing" as "can't preview".
  if (shownPhase === 'failed') return <div className="flex flex-wrap items-center justify-center gap-3 rounded-lg p-3 text-sm text-muted-foreground" data-testid="recording-video" data-phase="failed">
    <span role="alert">{t('reviewVideoUnavailable')}</span>
    <Button variant="outline" className="h-11" onClick={() => { failures.current = 0; setPhase('loading'); setLoad((value) => value + 1); }}>{t('reviewVideoReload')}</Button>
  </div>;
  return <div className={`relative ${shownPhase === 'ok' ? '' : 'min-h-60'}`} data-testid="recording-video" data-phase={shownPhase} aria-busy={shownPhase === 'loading'}>
    {url && <video key={url} ref={(media) => { mediaRef.current = media; if (videoRef) videoRef.current = media; }} src={videoPreviewUrl(url)} controls playsInline preload="auto" className="max-h-[50dvh] w-full rounded-lg object-contain" onError={failed} onLoadedData={ready} onCanPlay={ready} onPlaying={ready} onWaiting={waiting} onStalled={(event) => { if (event.currentTarget.readyState < HTMLMediaElement.HAVE_FUTURE_DATA) waiting(event); }} />}
    {shownPhase === 'loading' && <div className="absolute inset-0 flex flex-col items-center justify-center gap-3 rounded-lg bg-muted p-4 text-center text-sm text-muted-foreground" role="status">
      <LoadingSpinner className="size-5" />
      <span>{t('reviewVideoPreparing')}</span>
    </div>}
  </div>;
}
