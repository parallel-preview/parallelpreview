import type { ReactNode } from 'react';
import { useTranslation } from '../i18n/react';
import { BoxPageBar } from '../components/boxes/BoxPageBar';
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from '../host/ui/dropdown-menu';
import { DesignUnitView } from '../components/boxes/DesignUnitView';
import { DesignMissing } from '../components/boxes/DesignMissing';
import { DesignScreen } from '../components/boxes/DesignScreen';
import { useAuthStore } from '../stores/authStore';
import { useDesign } from '../lib/useDesigns';
import { useDesignDelete } from '../lib/designLocal';
import { designUnitPath } from '../lib/designs';
import { boxTitle, liveState } from '../lib/boxStatus';
import { navigate } from '../lib/router';
import type { Design } from '../api/types';

// DesignPage: a design's own page (/design/<dsg_…>), opened from home. A design belongs to the account and the AI conversation that drew it, not to a box.
//   Title bar  same as the box page (BoxPageBar): the topic, a small "Draft · Not final" line below it, and back to the list; wide windows put the canvas's version,
//              view and tools in the middle. On a phone it is one line with the topic and version, tapped for what changed, the versions, all screens and final.
//              On the right the final button (wide windows) and "⋯": the linked box (opens that box page on this design; not tappable once the box stopped)
//              and "Delete this design" (confirms, deletes every version, returns to the list).
//   Content    the draft canvas fills the page (DesignUnitView).
//   Anyone with the link can view and give feedback: other signed-in accounts circle, talk and type too, recorded under their account, and only see what they sent;
//   the final button and "⋯" are only for the account that drew it. Signed-out visitors get the public page (PublicDesignPage), not this one.

const menuItem = 'px-3 py-2 text-[0.875rem]';

export function DesignPage({ designId }: { designId: string }) {
  const { t } = useTranslation();
  const session = useAuthStore((s) => s.session);
  const token = session?.token || '';
  const { designs, owner, failed, missing, reload } = useDesign(token, designId);
  // The linked box follows the latest version (a design records the last box it was given)
  const latest = designs?.reduce<Design | undefined>((newest, design) => !newest || design.version > newest.version ? design : newest, undefined);
  const { deleting, failed: deleteFailed, remove: removeDesign } = useDesignDelete(token);
  const remove = async () => {
    if (latest && await removeDesign(designId, latest.topic)) navigate('/');
  };
  if (!session) return null;
  const inBox = owner && latest?.boxId ? { name: t('designInBox', { name: latest.boxName || boxTitle(undefined, latest.boxId) }), stopped: liveState(latest.boxStatus || '') === 'stopped' } : null;
  const more = latest && owner && <DropdownMenu>
    <DropdownMenuTrigger asChild><button type="button" aria-label={t('reviewMore')} className="flex size-11 items-center justify-center rounded-lg text-xl hover:bg-muted" data-testid="design-more">⋯</button></DropdownMenuTrigger>
    <DropdownMenuContent align="end" className="w-60" data-testid="design-more-menu">
      {inBox && <DropdownMenuItem className={menuItem} disabled={inBox.stopped} onSelect={() => navigate(designUnitPath(latest.boxId!, latest.topic))} data-testid="design-page-box" data-stopped={inBox.stopped || undefined}>{inBox.name}</DropdownMenuItem>}
      <DropdownMenuItem variant="destructive" className={menuItem} disabled={deleting} onSelect={() => void remove()} data-testid="design-delete">{t('designDeleteAction')}</DropdownMenuItem>
    </DropdownMenuContent>
  </DropdownMenu>;
  const bar = (controls: ReactNode, final: ReactNode, state: string, heading?: ReactNode) => <BoxPageBar heading={heading} title={latest?.topic || ''} status={latest ? [t('boxUnit_draft'), state].filter(Boolean).join(' · ') : ''} onBack={() => navigate('/')}
    actions={<>{controls}{final}{more}</>} />;
  return <DesignScreen className="h-full" data-testid="design-page" data-design-id={designId}>
    {missing && !designs ? <>{bar(null, null, '')}<DesignMissing /></>
    : <DesignUnitView key={designId} token={token} owner={session.user.tenantId} designs={designs} failed={failed} onRetry={() => void reload()}
      topic={latest?.topic || ''} onTopicChange={() => {}} manage={owner} bar={({ controls, heading, final, state }) => bar(controls, final, state, heading)}
      banner={deleteFailed && <p role="alert" className="shrink-0 px-4 py-2 text-sm text-destructive" data-testid="design-delete-error">{t('designDeleteFailed')}</p>} />}
  </DesignScreen>;
}
