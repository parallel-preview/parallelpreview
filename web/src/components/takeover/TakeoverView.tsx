import { useEffect, useRef } from 'react';
import { useTranslation } from '../../i18n/react';
import { Button, iconRegistry } from '../../shell';
import { useTakeoverControls } from './useTakeoverControls';
import { STATUS_LABEL_KEYS, TAKEOVER_BAR_HEIGHT, TakeoverActionButtons, TakeoverBody, TakeoverFullscreenBar, TakeoverRequestText } from './TakeoverParts';
import { useScreenFullscreen } from '../../lib/useFullscreen';
import { useIsCompactLayout } from '../../lib/layout';
import { hasTouch } from '../../lib/platform';
import { isReviewAccessToken } from '../../lib/reviewAccess';

const EnlargeIcon = iconRegistry['enlarge-topleft'];
const MinifyIcon = iconRegistry['minify-topleft'];

interface Props {
  boxId: string;
  token: string;
  // Embedded in an MCP host iframe or another page: no app navigation, only the result is shown after handing back
  embedded?: boolean;
  onOpenFullPage?: () => void;
  // Draw only the box's screen: another app opens the takeover page inside its own sign-in screen, and that app draws the title and done button
  screenOnly?: boolean;
}

// TakeoverView — the standalone takeover page: opened by signed-out people from a takeover link, or embedded in an MCP host.
// Signed-in people take over inside the app through BoxTakeoverPage, with status and buttons in that page's title bar.
export function TakeoverView({ boxId, token, embedded = false, onOpenFullPage, screenOnly = false }: Props) {
  const { t } = useTranslation();
  const c = useTakeoverControls(boxId, token);
  const screenRef = useRef<HTMLDivElement>(null);
  const fullscreen = useScreenFullscreen(screenRef);
  const covering = fullscreen.active && !fullscreen.native;
  const { session } = c;
  const compact = useIsCompactLayout();

  // On phones, takeover goes full screen right away, with controls in the bar at the top; not when embedded in an MCP host or drawing only the screen
  const { enter: enterFullscreen } = fullscreen;
  useEffect(() => {
    if (!embedded && !screenOnly && compact && hasTouch) enterFullscreen();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  if (screenOnly) {
    return (
      <div className="relative h-full w-full bg-[var(--stage-background)]" data-testid="takeover-view" data-status={session.status} data-view="screen">
        <TakeoverBody c={c} embedded zoomable={compact} />
      </div>
    );
  }

  return (
    <div className="flex h-full w-full flex-col bg-background text-foreground" data-testid="takeover-view" data-status={session.status}>
      <div
        className="flex h-11 shrink-0 items-center gap-2 border-b border-border bg-card px-3 text-[13px]"
        style={{ paddingTop: 'var(--app-inset-top)', height: 'calc(44px + var(--app-inset-top))' }}
      >
        <span className={`tk-status-dot ${session.status}`} title={t(STATUS_LABEL_KEYS[session.status])} data-testid="status-dot" />
        <span className={`font-mono text-[12px] text-muted-foreground ${compact ? 'max-w-16 truncate' : ''}`} title={boxId} data-testid="box-id">{boxId}</span>
        <span className="text-muted-foreground" data-testid="status-label">{t(STATUS_LABEL_KEYS[session.status])}</span>
        {!compact && session.viewers > 0 && (
          <span className="text-muted-foreground" data-testid="viewers">{t('takeoverViewers', { count: session.viewers })}</span>
        )}
        <div className="min-w-0 flex-1 truncate" data-testid="ai-waiting">
          {!compact && !isReviewAccessToken(token) && <TakeoverRequestText c={c} />}
        </div>
        {!embedded && (
          <Button
            variant="outline"
            size="icon-sm"
            className={compact ? 'size-11 shrink-0' : undefined}
            aria-label={fullscreen.active ? t('takeoverExitFullscreen') : t('takeoverFullscreen')}
            title={fullscreen.active ? t('takeoverExitFullscreen') : t('takeoverFullscreen')}
            onClick={fullscreen.toggle}
            data-testid="fullscreen-toggle"
          >{fullscreen.active ? <MinifyIcon /> : <EnlargeIcon />}</Button>
        )}
        {embedded && onOpenFullPage && (
          <Button variant="outline" size="sm" onClick={onOpenFullPage} data-testid="open-full-page">{t('mcpOpenFull')}</Button>
        )}
        {!covering && <TakeoverActionButtons c={c} large={compact} />}
      </div>
      <div
        ref={screenRef}
        className={covering ? 'fixed inset-0 bg-[var(--stage-background)]' : 'relative min-h-0 flex-1 bg-[var(--stage-background)]'}
        style={covering ? { zIndex: 'var(--z-overlay)', paddingTop: TAKEOVER_BAR_HEIGHT, paddingBottom: 'var(--app-inset-bottom)' } : undefined}
      >
        {covering && <TakeoverFullscreenBar c={c} onExitFullscreen={fullscreen.toggle} />}
        <TakeoverBody c={c} embedded={embedded} rotateToFit={fullscreen.active && !compact} zoomable={compact} />
        {fullscreen.active && !covering && (
          <button
            type="button"
            onClick={fullscreen.toggle}
            className="absolute right-3 flex size-11 items-center justify-center rounded-full bg-black/55 text-white"
            style={{ top: 'calc(12px + var(--app-inset-top))' }}
            aria-label={t('takeoverExitFullscreen')}
            title={t('takeoverExitFullscreen')}
            data-testid="fullscreen-exit"
          >
            <MinifyIcon className="size-5" />
          </button>
        )}
      </div>
    </div>
  );
}
