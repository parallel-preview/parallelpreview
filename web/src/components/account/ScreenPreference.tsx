import { useEffect, useRef, useState } from 'react';
import { useTranslation } from '../../i18n/react';
import { api } from '../../api/client';
import type { ScreenOrientation } from '../../api/types';
import { Button, Checkbox } from '../../shell';
import { SHELL_SETTINGS, type Surface } from '../common/surface';

const ORIENTATIONS = ['portrait', 'landscape'] as const;

// Whether boxes default to portrait or landscape (affects only boxes opened afterwards). On the app's settings page (page) you
// choose and press save; in the shell's account (shell) it follows the shell's preference radio buttons
// (like display size): saved on click, reverted if saving fails.
export function ScreenPreference({ token, surface = 'page' }: { token: string; surface?: Surface }) {
  const { t } = useTranslation();
  const shell = surface === 'shell';
  // The shell's radio saves on click: neither is checked until the server value is read (no checking portrait and then jumping);
  // the settings page starts at portrait
  const [orientation, setOrientation] = useState<ScreenOrientation | null>(shell ? null : 'portrait');
  // The value on the server: one click on the shell's radio calls choose from both the label and the Checkbox inside, so the same value is ignored
  const saved = useRef<ScreenOrientation | null>(shell ? null : 'portrait');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  useEffect(() => {
    let cancelled = false;
    void api.me(token).then((me) => {
      // Never set (missing or empty) means the box default: portrait
      const value = me.tenant.screenOrientation || 'portrait';
      // Already clicked before the value came back (shell radio): keep the click, don't overwrite it
      if (cancelled || (shell && saved.current !== null)) return;
      saved.current = value;
      setOrientation(value);
    }).catch(() => {});
    return () => { cancelled = true; };
  }, [token, shell]);
  const save = async () => {
    if (!orientation) return;
    setBusy(true); setError('');
    try { await api.setScreenOrientation(token, orientation); }
    catch { setError(t('reviewSaveFailed')); }
    finally { setBusy(false); }
  };
  const choose = (value: ScreenOrientation) => {
    if (value === saved.current) return;
    const previous = saved.current;
    saved.current = value;
    setOrientation(value);
    setError('');
    api.setScreenOrientation(token, value).catch(() => {
      if (saved.current !== value) return;
      saved.current = previous;
      setOrientation(previous);
      setError(t('reviewSaveFailed'));
    });
  };

  if (surface === 'shell') {
    return <div className={SHELL_SETTINGS.section} data-testid="screen-preference" data-surface="shell">
      <h3>{t('screenPreferenceTitle')}</h3>
      <div className={SHELL_SETTINGS.options}>
        {ORIENTATIONS.map((value) => <label key={value} className="cursor-pointer" onClick={() => choose(value)} data-testid={`screen-${value}`}>
          <Checkbox className="rounded-full" checked={orientation === value} onCheckedChange={() => choose(value)} />
          <span className={orientation === value ? SHELL_SETTINGS.optionChecked : ''}>{t(`screen_${value}`)}</span>
        </label>)}
      </div>
      <p className={SHELL_SETTINGS.hint}>{t('screenPreferenceHint')}</p>
      {error && <p role="alert" className="mt-2 text-sm text-destructive">{error}</p>}
    </div>;
  }
  return <section className="flex flex-col gap-4 rounded-[12px] bg-card p-5 shadow-[var(--shadow-s)]" data-testid="screen-preference">
    <div>
      <h2 className="text-[15px] font-semibold">{t('screenPreferenceTitle')}</h2>
      <p className="mt-1 text-[13px] text-muted-foreground">{t('screenPreferenceHint')}</p>
    </div>
    <div className="grid gap-3 sm:grid-cols-2">
      {ORIENTATIONS.map((value) => <button key={value} type="button" aria-pressed={orientation === value}
        className={`flex min-h-24 items-center gap-4 rounded-xl border-2 p-4 text-left ${orientation === value ? 'border-primary' : 'border-border'}`}
        onClick={() => setOrientation(value)} data-testid={`screen-${value}`}>
        <span aria-hidden className={`block shrink-0 rounded border-2 border-current ${value === 'portrait' ? 'h-12 w-6' : 'h-7 w-12'}`} />
        <span>{t(`screen_${value}`)}</span>
      </button>)}
    </div>
    {error && <p role="alert" className="text-sm text-destructive">{error}</p>}
    <Button disabled={busy} onClick={() => void save()}>{t('save')}</Button>
  </section>;
}
