import { type CSSProperties, type ReactNode } from 'react';
import { useTranslation } from '../../i18n/react';
import { isElectron, isMacOS } from '../../lib/platform';
import { agentLabel } from '../../lib/agentName';
import { openOrigin, visibleOriginLink } from '../../lib/originLink';
import { useIsCompactLayout } from '../../lib/layout';
import { useInOverlay } from '../../lib/router';
import { Button, iconRegistry } from '../../shell';
import ExternalIcon from '../../assets/icon_external_24.svg?react';

const ArrowLeftIcon = iconRegistry['arrow-left'];

// BoxPageBar: the box page's single title bar: back, title (with a small line below for the agent name and status), and
// buttons on the right.
// Shared by read-only view and takeover; during takeover the status and hand-back buttons also go in this bar instead of a
// second toolbar.
// The arrow and the title text to its right form one back touch target, wrapping only its own content rather than the whole bar.
// When the box was opened by a host app's AI (originUrl), a "back to conversation" button comes first on the right, returning
// to the conversation that opened the box;
// it is as tall as the other buttons in the bar (actionSize), and on narrow screens shows only its icon like "Screenshots &
// recordings", with a 44x44 touch target.

interface Props {
  title: string;
  // Replaces the title and status lines with a block that is tappable itself (a draft page on a phone opens its menu); back keeps only the arrow
  heading?: ReactNode;
  clientName?: string;
  status?: ReactNode;
  actions?: ReactNode;
  // The AI conversation that opened the box (cubelv://session/...); no button if absent or the scheme isn't allowlisted
  originUrl?: string;
  // Size of the right-hand buttons: sm for takeover on the box page, lg on the viewing and takeover pages
  actionSize?: 'sm' | 'lg';
  // Without it there is no back button (signed out on the box URL: nowhere to go back to), only the title
  onBack?: () => void;
}

function BackToOriginButton({ url, size }: { url: string; size: 'sm' | 'lg' }) {
  const { t } = useTranslation();
  const compact = useIsCompactLayout();
  const label = t('boxBackToOrigin');
  return (
    <Button
      variant="outline"
      size={compact ? 'icon-lg' : size}
      className={compact ? 'touch-input:size-11' : undefined}
      onClick={() => openOrigin(url)}
      aria-label={label}
      title={label}
      data-testid="box-page-origin"
    >
      <ExternalIcon className="size-4" />
      {!compact && label}
    </Button>
  );
}

export function BoxPageBar({ title, heading: ownHeading, clientName, status, actions, originUrl, actionSize = 'sm', onBack }: Props) {
  const { t } = useTranslation();
  // Opened as an overlay on top of that conversation (a review card in the conversation): the person is already there, so no
  // "back to conversation"
  const inOverlay = useInOverlay();
  const origin = inOverlay ? null : visibleOriginLink(originUrl);
  const heading = ownHeading ? null : (
    <span className="flex min-w-0 flex-col justify-center">
      <span className="truncate font-heading text-[15px] font-medium leading-[20px]" data-testid="box-page-title">{title}</span>
      <span className="truncate text-[12px] leading-[16px] text-muted-foreground" title={clientName || undefined} data-testid="box-page-status">
        {clientName && <>{agentLabel(clientName)} · </>}
        {status}
      </span>
    </span>
  );
  return (
    <div
      className="flex shrink-0 items-center gap-2 border-b border-border bg-card pr-3"
      style={{
        paddingTop: 'var(--app-inset-top)',
        height: 'calc(52px + var(--app-inset-top))',
        paddingLeft: isElectron && isMacOS ? 86 : 4,
        WebkitAppRegion: isElectron ? 'drag' : undefined,
      } as CSSProperties}
      data-testid="box-page-bar"
    >
      {onBack ? (
        <button
          type="button"
          onClick={onBack}
          className={`flex items-center gap-2 py-1 text-left ${ownHeading ? 'shrink-0' : 'min-w-0'}`}
          style={{ WebkitAppRegion: 'no-drag' } as CSSProperties}
          aria-label={t('back')}
          data-testid="box-page-back"
        >
          <span className="flex size-9 shrink-0 items-center justify-center text-muted-foreground touch-input:size-11">
            <ArrowLeftIcon className="size-5" />
          </span>
          {heading}
        </button>
      ) : (
        <div className="flex min-w-0 items-center py-1 pl-3 text-left">
          {heading}
        </div>
      )}
      {ownHeading && <div className="flex min-w-0" style={{ WebkitAppRegion: 'no-drag' } as CSSProperties}>{ownHeading}</div>}
      <div className={ownHeading ? 'flex-1' : 'min-w-0 flex-1'} />
      <div className="flex shrink-0 items-center gap-2" style={{ WebkitAppRegion: 'no-drag' } as CSSProperties}>
        {origin && <BackToOriginButton url={origin} size={actionSize} />}
        {actions}
      </div>
    </div>
  );
}
