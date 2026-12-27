import { useCallback, useEffect, useState, type ReactNode } from 'react';
import { useTranslation } from '../../i18n/react';
import { ReportEditor, captureFrame, reportDraftKey, type ReportSource } from '../../shell';
import { reviewDraftOwner, reviewTokenFor } from '../../lib/reviewAccess';
import { reportDictation } from '../../lib/voice/useVoiceDictation';
import { closeLayer, pushLayer } from '../../lib/router';
import { useAuthStore } from '../../stores/authStore';

// useFrameReport: "report this": take the frame where the recording is paused (or a screenshot) to circle, talk and write,
// saving it into this box's report draft.
// Shared by the large image viewer (MediaViewer) and the box page's self-test recording (SelfTestView). The circling layer sits
// on top, and the phone's back button closes only it;
// callers must call open during the tap itself (pushLayer follows that gesture).
export function useFrameReport(boxId: string | undefined, reviewId?: string): {
  open: (element: HTMLVideoElement | HTMLImageElement, label: string, at: string) => Promise<void>;
  editor: ReactNode;
  error: string;
  active: boolean;
  ready: boolean;
} {
  const { t } = useTranslation();
  const session = useAuthStore((state) => state.session);
  const token = (boxId ? reviewTokenFor(boxId) : '') || session?.token || '';
  const owner = (boxId ? reviewDraftOwner(boxId) : '') || session?.user.tenantId || '';
  const [report, setReport] = useState<{ image: Blob; source: ReportSource } | null>(null);
  const [error, setError] = useState('');

  const open = useCallback(async (element: HTMLVideoElement | HTMLImageElement, label: string, at: string) => {
    try {
      const video = element instanceof HTMLVideoElement;
      if (video) element.pause();
      const image = await captureFrame(element);
      pushLayer();
      setReport({ image, source: { kind: 'step', label, at, seconds: video ? element.currentTime : undefined } });
      setError('');
    } catch {
      setError(t('reportCaptureFailed'));
    }
  }, [t]);

  // The back button (popping that pushLayer entry) closes only the circling layer
  useEffect(() => {
    if (!report) return;
    const onPop = () => setReport(null);
    window.addEventListener('popstate', onPop);
    return () => window.removeEventListener('popstate', onPop);
  }, [report]);

  const editor = report && boxId && token
    ? <ReportEditor image={report.image} source={report.source} draftKey={reportDraftKey(owner, boxId)} reviewId={reviewId} useDictation={reportDictation(token)} voiceConsentBody={t('voiceConsentBody')} onClose={() => { if (!closeLayer()) setReport(null); }} />
    : null;
  return { open, editor, error, active: !!report, ready: !!boxId && !!token };
}
