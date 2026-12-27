import { useTranslation } from '../../i18n/react';
import { iconRegistry } from '../../shell';
import type { BoxUnit } from '../../lib/designs';
import { boxTitle } from '../../lib/boxStatus';
import { useDesignDelete } from '../../lib/designLocal';
import { designPath, navigate } from '../../lib/router';
import { formatTimeAgo } from '../../lib/time';
import { intlLocale } from '../../i18n/config';
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from '../../host/ui/dropdown-menu';
import type { BoxSummary, Design } from '../../api/types';

// Older app shells may lack these icon names: draw nothing
const PhotoIcon: (typeof iconRegistry)['photo'] = iconRegistry.photo ?? (() => null);

// DesignCells: the two design-related parts of the home page (pages/BoxesPage.tsx): drafts not yet final are listed together
// with boxes waiting for you.
// Everything on the home page is waiting for someone to look at or change it, so there is no read / unread: no red dot and no
// "mark all as read".
//   ReadyTags   the row of tags under the product tabs ("Box / Draft"): kinds this page doesn't have are hidden (readyTags in lib/designs.ts).
//               A different thing from product tabs: outlined pills with a light fill when selected.
//               No "all": tapping one shows only that kind, tapping again clears it, one at a time.
//               Avoid wrapping, in English too: a single row, scrolling sideways only when it truly doesn't fit.
//   DesignRow   the latest version of a design: tapping opens its design page (/design/<dsg_...>). With a linked box it says
//               which box; the design stays listed after the box stops.
//               The first line is the topic, with the "draft" kind tag after the time. The thumbnail is the first image; with no image,
//               an image icon instead of an empty frame.
//               The "..." on the right is the same menu as the design page: "Delete this design", confirmed before deleting, then
//               removed from the list at once; if deleting fails, a line under the row says so.

interface TagsProps {
  tags: BoxUnit[];
  // Which kind is being shown alone; null means no filter
  active: BoxUnit | null;
  counts: Record<BoxUnit, number>;
  onChange: (tag: BoxUnit | null) => void;
}

export function ReadyTags({ tags, active, counts, onChange }: TagsProps) {
  const { t } = useTranslation();
  return <nav className="flex shrink-0 gap-1 overflow-x-auto overscroll-x-contain [scrollbar-width:none] [&::-webkit-scrollbar]:hidden" data-testid="ready-tags">
    {tags.map((tag) => (
      <button key={tag} type="button" aria-pressed={active === tag} onClick={() => onChange(active === tag ? null : tag)} data-testid={`ready-tag-${tag}`}
        className={`flex-none rounded-full border px-2 py-1 text-xs whitespace-nowrap transition-colors ${active === tag
          ? 'border-primary bg-primary/10 font-semibold text-primary-text'
          : 'border-border bg-background text-foreground/60 hover:border-primary/50 hover:text-foreground/85'}`}>
        {t(`boxUnit_${tag}`)}
        <span className="ml-0.5 opacity-70" data-testid={`ready-tag-count-${tag}`}>{counts[tag]}</span>
      </button>
    ))}
  </nav>;
}

interface RowProps {
  design: Design;
  boxes: BoxSummary[];
  now: number;
  token: string;
}

export function DesignRow({ design, boxes, now, token }: RowProps) {
  const { t, i18n } = useTranslation();
  const { deleting, failed, remove } = useDesignDelete(token);
  const box = design.boxId ? boxes.find((item) => item.id === design.boxId) : undefined;
  const name = design.boxId ? design.boxName || boxTitle(box, design.boxId) : '';
  const thumb = design.images[0]?.url;
  return <li className="flex flex-col gap-1">
    <div className="relative">
      <button type="button" className="flex w-full items-center gap-3 rounded-[12px] bg-card p-3 pr-14 text-left shadow-[0_1px_5px_color-mix(in_srgb,var(--foreground)_17%,transparent)] outline-none focus-visible:ring-2 focus-visible:ring-ring"
        onClick={() => navigate(designPath(design.designId))} data-testid="design-row" data-design-id={design.designId}>
        <span className="flex size-[72px] shrink-0 items-center justify-center overflow-hidden rounded-[8px] bg-muted">
          {thumb ? <img src={thumb} alt="" className="max-h-full max-w-full object-contain" />
            : <PhotoIcon className="size-8 text-muted-foreground" />}
        </span>
        <span className="flex min-w-0 flex-1 flex-col gap-1">
          <span className="truncate font-heading text-[15px] font-medium" data-testid="design-row-topic">{design.topic}</span>
          <span className="flex min-w-0 items-center gap-2">
            <span className="text-[12px] text-muted-foreground" data-testid="design-row-version">{t('designVersionAgo', { version: design.version, when: formatTimeAgo(design.createdAt, intlLocale(i18n.language), now) })}</span>
            <span className="shrink-0 rounded-full border border-border px-2 py-[1px] text-[11px] text-muted-foreground" data-testid="design-row-kind">{t('boxUnit_draft')}</span>
          </span>
          {name && <span className="truncate text-[13px]" data-testid="design-row-box">{t('designInBox', { name })}</span>}
        </span>
      </button>
      <DropdownMenu>
        <DropdownMenuTrigger asChild><button type="button" aria-label={t('reviewMore')} className="absolute right-1.5 top-1/2 flex size-11 -translate-y-1/2 items-center justify-center rounded-lg text-xl text-muted-foreground hover:bg-muted" data-testid="design-row-more">⋯</button></DropdownMenuTrigger>
        <DropdownMenuContent align="end" className="w-60" data-testid="design-row-more-menu">
          <DropdownMenuItem variant="destructive" className="px-3 py-2 text-[0.875rem]" disabled={deleting} onSelect={() => void remove(design.designId, design.topic)} data-testid="design-row-delete">{t('designDeleteAction')}</DropdownMenuItem>
        </DropdownMenuContent>
      </DropdownMenu>
    </div>
    {failed && <p role="alert" className="px-1 text-[13px] text-destructive-text" data-testid="design-row-delete-error">{t('designDeleteFailed')}</p>}
  </li>;
}
