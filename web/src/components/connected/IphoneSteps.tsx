import { useTranslation } from '../../i18n/react';
import { Button } from '../../shell';
import { TESTFLIGHT_APP_URL, TESTFLIGHT_JOIN_URL } from '../../lib/connectedLinks';

// iPhone: the app is still in TestFlight, so installing takes two steps
export function IphoneSteps() {
  const { t } = useTranslation();
  return <div className="flex w-full flex-col gap-3" data-testid="connected-iphone-steps">
    <p className="m-0 leading-relaxed text-muted-foreground">{t('connectedIphoneHint')}</p>
    <div className="flex flex-col gap-2">
      <Button asChild variant="secondary"><a href={TESTFLIGHT_APP_URL} data-testid="connected-testflight">{t('connectedTestflight')}</a></Button>
      <Button asChild variant="secondary"><a href={TESTFLIGHT_JOIN_URL} data-testid="connected-install">{t('connectedInstall')}</a></Button>
    </div>
  </div>;
}
