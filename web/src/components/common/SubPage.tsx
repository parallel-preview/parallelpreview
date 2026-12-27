import { type ReactNode } from 'react';
import { useTranslation } from '../../i18n/react';
import { Button, iconRegistry } from '../../shell';

const BackIcon = iconRegistry['arrow-left'];

// Sub-pages such as settings and billing: their own title bar has only a back button, without the app title bar's logo, name and gear.
export function SubPage({ onBack, children, testId }: { onBack: () => void; children: ReactNode; testId?: string }) {
  const { t } = useTranslation();
  return (
    <div className="flex h-full min-h-0 flex-col" data-testid={testId}>
      <header className="flex shrink-0 items-center px-3 py-2">
        <Button variant="ghost" size="icon" onClick={onBack} aria-label={t('back')} data-testid="nav-back"><BackIcon className="size-5" /></Button>
      </header>
      <div className="min-h-0 flex-1">{children}</div>
    </div>
  );
}
