import { useEffect, useState } from 'react';
import { useTranslation } from '../../i18n/react';
import { Switch, iconRegistry } from '../../shell';
import { api } from '../../api/client';
import type { TwinRule, TwinSettings, TwinSource } from '../../api/types';
import { SHELL_SETTINGS, type Surface } from '../common/surface';

const NextIcon = iconRegistry['chevron-right'] ?? (() => null);
const BackIcon = iconRegistry['chevron-left'] ?? (() => null);
const TrashIcon = iconRegistry['trash'] ?? (() => null);

// TwinSection: the "review twin" in settings: a switch (applies to all boxes, on by default) and the rules it learned.
// One rule per line, with where it was learned underneath; open one to see your original words, and delete what you don't want
// (deleted rules won't be learned again).
// On the app's settings page (page) it is a card; in the shell's account (shell) it looks like the shell's preferences. Viewing
// rules replaces this block with the rule list, with a back row on top.
export function TwinSection({ token, surface = 'page' }: { token: string; surface?: Surface }) {
  const { t } = useTranslation();
  const [settings, setSettings] = useState<TwinSettings | null>(null);
  const [view, setView] = useState<'main' | 'rules'>('main');
  const [open, setOpen] = useState('');
  const [error, setError] = useState('');
  useEffect(() => { api.twinSettings(token).then(setSettings, () => setError(t('reviewSaveFailed'))); }, [token]); // eslint-disable-line react-hooks/exhaustive-deps
  const toggle = (on: boolean) => {
    if (!settings) return;
    const previous = settings;
    setSettings({ ...settings, on });
    setError('');
    api.setTwin(token, on).then(setSettings, () => { setSettings(previous); setError(t('reviewSaveFailed')); });
  };
  const remove = (rule: TwinRule) => {
    if (!settings) return;
    const previous = settings;
    setSettings({ ...settings, rules: settings.rules.filter((item) => item.id !== rule.id) });
    api.deleteTwinRule(token, rule.id).then(setSettings, () => { setSettings(previous); setError(t('reviewSaveFailed')); });
  };
  const shell = surface === 'shell';
  const errorLine = error && <p role="alert" className="mt-2 text-sm text-destructive">{error}</p>;

  if (view === 'rules') {
    return <section className={shell ? SHELL_SETTINGS.section : 'flex flex-col gap-3 rounded-[12px] bg-card p-5 shadow-[var(--shadow-s)]'} data-testid="twin-rules">
      <button type="button" className="flex min-h-11 items-center gap-2 text-left text-[15px] font-semibold" onClick={() => { setView('main'); setOpen(''); }} data-testid="twin-rules-back">
        <BackIcon className="size-5" aria-hidden />{t('twinRulesTitle')}
      </button>
      {!settings?.rules.length ? <p className="text-[13px] text-muted-foreground">{t('twinRulesEmpty')}</p>
        : <ul className="flex flex-col gap-2">
          {settings.rules.map((rule) => {
            const expanded = open === rule.id;
            return <li key={rule.id} className="rounded-xl bg-muted p-3" data-testid="twin-rule">
              <button type="button" className="flex w-full flex-col items-start gap-1 text-left" aria-expanded={expanded} onClick={() => setOpen(expanded ? '' : rule.id)}>
                <span className="break-words text-sm">{rule.text}</span>
                {rule.sources[0] && <span className="text-xs text-muted-foreground">{sourceLine(t, rule.sources[0])}</span>}
              </button>
              {expanded && <div className="mt-2 flex flex-col gap-2">
                {rule.sources.map((source, i) => <p key={i} className="rounded-lg bg-background p-2 text-[13px]">
                  {t('twinRuleWords', { words: source.quote })}<span className="block text-xs text-muted-foreground">{sourceLine(t, source)}</span>
                </p>)}
                <button type="button" className="flex min-h-11 items-center gap-2 self-end text-sm text-destructive" onClick={() => remove(rule)} data-testid="twin-rule-delete">
                  <TrashIcon className="size-4" aria-hidden />{t('twinDeleteRule')}
                </button>
              </div>}
            </li>;
          })}
        </ul>}
      {errorLine}
    </section>;
  }

  const rulesRow = <button type="button" className="flex min-h-11 w-full items-center justify-between gap-3 text-left text-sm" onClick={() => setView('rules')} disabled={!settings} data-testid="twin-open-rules">
    {t('twinRules', { count: settings?.rules.length ?? 0 })}<NextIcon className="size-5 shrink-0 text-muted-foreground" aria-hidden />
  </button>;
  const switcher = <Switch checked={!!settings?.on} disabled={!settings} onCheckedChange={toggle} aria-label={t('twinTitle')} data-testid="twin-switch" />;
  if (shell) {
    return <div className={SHELL_SETTINGS.section} data-testid="twin-section" data-surface="shell">
      <h3>{t('twinTitle')}</h3>
      <div className="flex items-start justify-between gap-4"><p className={SHELL_SETTINGS.hint}>{t('twinHint')}</p>{switcher}</div>
      {rulesRow}
      {errorLine}
    </div>;
  }
  return <section className="flex flex-col rounded-[12px] bg-card shadow-[var(--shadow-s)]" data-testid="twin-section">
    <div className="flex items-start justify-between gap-4 p-5">
      <div className="min-w-0">
        <h2 className="text-[15px] font-semibold">{t('twinTitle')}</h2>
        <p className="mt-1 text-[13px] text-muted-foreground">{t('twinHint')}</p>
      </div>
      {switcher}
    </div>
    <div className="border-t border-border px-5 py-1">{rulesRow}</div>
    {error && <p role="alert" className="px-5 pb-4 text-sm text-destructive">{error}</p>}
  </section>;
}

// sourceLine: the line under a rule: where it was learned, and on which day
function sourceLine(t: (key: string, values?: Record<string, unknown>) => string, source: TwinSource): string {
  const where = source.kind === 'report' ? t('twinFromReport') : source.kind === 'reply' ? t('twinFromChat', { where: source.where || '' }) : source.where || '';
  const day = source.at ? new Date(source.at).toLocaleDateString(undefined, { month: 'numeric', day: 'numeric' }) : '';
  return [where, day].filter(Boolean).join(' · ');
}
