import { useTranslation } from '../../i18n/react';
import { ToggleGroup, ToggleGroupItem } from '../../shell';
import type { TalkTo } from '../../lib/reviewTalk';

const cell = 'h-auto min-h-11 min-w-0 gap-1.5 whitespace-normal rounded-md border border-border px-2 py-1 text-sm leading-4 text-foreground opacity-100 data-[state=on]:border-primary data-[state=on]:font-semibold';

// During "use it" the product is listening too: who you are talking to now (lib/reviewTalk.ts). The checked one hears you; when the product isn't listening only telling the AI remains.
export function ReviewTalkSwitch({ to, listening, pick }: { to: TalkTo; listening: boolean; pick: (to: TalkTo) => void }) {
  const { t } = useTranslation();
  const item = (value: TalkTo, label: string) => <ToggleGroupItem value={value} className={cell} disabled={value === 'product' && !listening} data-testid={`review-talk-${value}`}>
    {to === value && <svg viewBox="0 0 24 24" className="size-4 shrink-0" fill="none" stroke="currentColor" strokeWidth="2.5" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true"><path d="M5 12.5l4.5 4.5L19 7.5" /></svg>}
    {label}
  </ToggleGroupItem>;
  return <div className="shrink-0 border-t border-border bg-card px-3 pt-2" data-testid="review-talk">
    <ToggleGroup type="single" value={to} onValueChange={(next) => { if (next) pick(next as TalkTo); }} aria-label={t('reviewTalkLabel')} className="grid w-full grid-cols-2 gap-2 border-0 p-0">
      {item('product', t('reviewTalkProduct'))}
      {item('ai', t('reviewTalkAi'))}
    </ToggleGroup>
  </div>;
}

// The tag in front of a transcript line said to the product
export function SaidToProductTag() {
  const { t } = useTranslation();
  return <span className="mr-1.5 inline-block rounded border border-border px-1 text-xs leading-4 text-muted-foreground" data-testid="said-to-product">{t('reviewSaidToProduct')}</span>;
}
