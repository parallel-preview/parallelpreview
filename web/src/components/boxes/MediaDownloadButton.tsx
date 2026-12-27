import { useRef, useState, type CSSProperties } from 'react';
import { useTranslation } from '../../i18n/react';
import { Button, iconRegistry } from '../../shell';
import { LoadingSpinner } from '../common/LoadingSpinner';
import { downloadReviewMedia, type DownloadMediaKind } from '../../lib/downloadMedia';

const SaveIcon = iconRegistry.save;

// labelClassName: class for the label text (the phone layout of the media viewer keeps only the icon and moves the text into sr-only)
export function MediaDownloadButton({ source, name, kind, contentType, className, labelClassName }: {
  source: Blob | string; name: string; kind: DownloadMediaKind; contentType?: string; className?: string; labelClassName?: string;
}) {
  const { t } = useTranslation();
  const [busy, setBusy] = useState(false), [failed, setFailed] = useState(false);
  const running = useRef(false);
  const download = async () => {
    if (running.current) return;
    running.current = true; setBusy(true); setFailed(false);
    try { if (!await downloadReviewMedia(source, name, kind, contentType)) setFailed(true); }
    catch { setFailed(true); }
    finally { running.current = false; setBusy(false); }
  };
  const label = t(busy ? 'mediaDownloading' : kind === 'image' ? 'mediaDownloadImage' : kind === 'video' ? 'mediaDownloadVideo' : 'mediaDownloadAudio');
  return <div className="flex shrink-0 flex-col items-end gap-1" style={{ WebkitAppRegion: 'no-drag' } as CSSProperties}>
    <Button type="button" variant="outline" className={`h-11 gap-2 px-3 ${className || ''}`} disabled={busy} aria-busy={busy} onClick={() => void download()} title={labelClassName ? label : undefined} data-testid="media-download" data-kind={kind}>
      <span className="inline-flex size-4">{busy ? <LoadingSpinner /> : <SaveIcon className="size-4" />}</span>
      {labelClassName ? <span className={labelClassName}>{label}</span> : label}
    </Button>
    {failed && <p role="alert" className="max-w-64 text-xs text-destructive">{t('mediaDownloadFailed')}</p>}
  </div>;
}
