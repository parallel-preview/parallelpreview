import { Button, Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from './host/ui';
import { grantVoiceConsent } from './voiceConsent';
import { useReviewTranslation } from './reviewI18n';

// Consent dialog shown the first time voice is used. Allowing is remembered on this device (voiceConsent.ts) and then
// capture starts. The caller states where the audio goes in title and body.
export function VoiceConsentDialog({ title, body, onAllow, onClose }: {
  title: string;
  body: string;
  onAllow: () => void;
  onClose: () => void;
}) {
  const { t } = useReviewTranslation();
  return <Dialog open onOpenChange={(open: boolean) => { if (!open) onClose(); }}>
    <DialogContent showCloseButton={false}>
      <DialogHeader>
        <DialogTitle>{title}</DialogTitle>
        <DialogDescription>{body}</DialogDescription>
      </DialogHeader>
      <DialogFooter>
        <Button variant="outline" onClick={onClose}>{t('voiceConsentLater')}</Button>
        <Button onClick={() => { grantVoiceConsent(); onClose(); onAllow(); }}>{t('voiceConsentAllow')}</Button>
      </DialogFooter>
    </DialogContent>
  </Dialog>;
}
