import { iconRegistry } from '../../shell';
import { useTranslation } from '../../i18n/react';

// Older app shells may lack these icon names: draw nothing
const PhotoIcon: (typeof iconRegistry)['photo'] = iconRegistry.photo ?? (() => null);

// DesignMissing: a design page (DesignPage when signed in, PublicDesignPage when signed out) got a 404: the URL is incomplete,
// or the design no longer exists.
export function DesignMissing() {
  const { t } = useTranslation();
  return <div className="mx-auto flex w-full max-w-3xl p-4 pt-1 sm:p-6 sm:pt-3">
    <div className="flex w-full flex-col items-center gap-2 rounded-[12px] bg-card px-6 py-12 text-center" data-testid="design-page-missing">
      <PhotoIcon className="size-8 text-muted-foreground" />
      <div className="text-[14px] font-medium">{t('designPageMissing')}</div>
      <div className="max-w-sm text-[13px] text-muted-foreground">{t('designPageMissingHint')}</div>
    </div>
  </div>;
}
