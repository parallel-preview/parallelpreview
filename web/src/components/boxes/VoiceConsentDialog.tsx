import { useTranslation } from '../../i18n/react';
import { Button, Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '../../shell';

// VoiceConsentDialog — before voice is used for the first time, explain that audio is sent to OpenAI (Apple guideline 5.1.2(i)). Shared by the box chat box and the report box;
// once agreed on this device it isn't asked again (the caller checks and records it with the SDK's hasVoiceConsent / grantVoiceConsent).
export function VoiceConsentDialog({ onClose, onAllow }: { onClose: () => void; onAllow: () => void }) {
  const { t } = useTranslation();
  return (
    <Dialog open onOpenChange={(o) => { if (!o) onClose(); }}>
      <DialogContent showCloseButton={false} data-testid="voice-consent-dialog">
        <DialogHeader>
          <DialogTitle>{t('voiceConsentTitle')}</DialogTitle>
          <DialogDescription>{t('voiceConsentBody')}</DialogDescription>
        </DialogHeader>
        <DialogFooter>
          <Button variant="outline" onClick={onClose}>{t('voiceConsentLater')}</Button>
          <Button onClick={onAllow} data-testid="voice-consent-allow">{t('voiceConsentAllow')}</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
