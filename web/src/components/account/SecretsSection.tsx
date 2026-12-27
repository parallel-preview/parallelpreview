import { useCallback, useEffect, useState } from 'react';
import { useTranslation } from '../../i18n/react';
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuTrigger } from '../../host/ui/dropdown-menu';
import { Button, Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle, Input, Textarea, iconRegistry } from '../../shell';
import { api } from '../../api/client';
import type { SecretMeta } from '../../api/types';
import { intlLocale } from '../../i18n/config';
import { isValidSecretName, secretValueTooLarge } from '../../lib/secrets';
import { formatDateTime } from '../../lib/time';
import { cn } from '../../lib/utils';
import { SHELL_SETTINGS, type Surface } from '../common/surface';

// Menu item size and padding follow the box page's "..." menu (BoxDetailPage)
const menuItem = 'px-3 py-2 text-[0.875rem]';
// The shell's "more" icon (used by the section in the shell's account, the same one as in the shell toolbar)
const MoreIcon = iconRegistry['more'];

type Editing = { mode: 'add' } | { mode: 'replace'; name: string };

// Secrets in settings: account-wide credentials (such as a token to clone a private repo); one only enters a box when the AI
// names it in sandbox_start.
// Values are write-only: kept only in the dialog's state and cleared on send or close; never written to localStorage or the
// console, and errors only show the backend's message.
// Font units follow the container: px inside the card, like neighbouring settings sections (so the name and second line don't
// swap sizes when the phone shell scales rem), and rem inside the dialog, like Dialog.
// In the shell's account (shell) it is drawn like a section of the shell's preferences (subheading; description and add button on
// one row, like the shell's "sidebar" row; list below), with rem font sizes like the shell.
export function SecretsSection({ token, surface = 'page' }: { token: string; surface?: Surface }) {
  const { t, i18n } = useTranslation();
  const locale = intlLocale(i18n.language);
  const [secrets, setSecrets] = useState<SecretMeta[] | null>(null);
  const [loadError, setLoadError] = useState('');
  // The title and fields must not jump back to "add" during the dialog's fade-out, so content and open state are kept separately
  const [editing, setEditing] = useState<Editing>({ mode: 'add' });
  const [editOpen, setEditOpen] = useState(false);
  const [name, setName] = useState('');
  const [value, setValue] = useState('');
  const [formError, setFormError] = useState('');
  const [busy, setBusy] = useState(false);
  const [deleting, setDeleting] = useState('');
  const [deleteOpen, setDeleteOpen] = useState(false);
  const [deleteError, setDeleteError] = useState('');

  const load = useCallback(async () => {
    try {
      const res = await api.listSecrets(token);
      setSecrets(res.secrets);
      setLoadError('');
    } catch (e) {
      setLoadError((e as Error).message);
    }
  }, [token]);

  useEffect(() => { void load(); }, [load]);

  const open = (next: Editing) => {
    setName(next.mode === 'replace' ? next.name : '');
    setValue('');
    setFormError('');
    setEditing(next);
    setEditOpen(true);
  };
  const close = () => {
    setEditOpen(false);
    setValue('');
    setFormError('');
  };

  const trimmedName = name.trim();
  const nameInvalid = editing.mode === 'add' && trimmedName !== '' && !isValidSecretName(trimmedName);
  const nameExists = editing.mode === 'add' && !!secrets?.some((s) => s.name === trimmedName);
  const tooLarge = secretValueTooLarge(value);
  const canSave = !busy && editOpen && isValidSecretName(trimmedName) && value !== '' && !tooLarge;

  const save = async () => {
    if (!canSave) return;
    setBusy(true);
    setFormError('');
    try {
      await api.putSecret(token, trimmedName, value);
      close();
      await load();
    } catch (e) {
      setFormError((e as Error).message);
    } finally {
      setBusy(false);
    }
  };

  const remove = async () => {
    if (!deleteOpen) return;
    setBusy(true);
    setDeleteError('');
    try {
      await api.deleteSecret(token, deleting);
      setDeleteOpen(false);
      await load();
    } catch (e) {
      setDeleteError((e as Error).message);
    } finally {
      setBusy(false);
    }
  };

  const shell = surface === 'shell';
  const small = shell ? 'text-[0.8125rem]' : 'text-[13px]';
  const addButton = shell
    ? <Button variant="outline" className="shrink-0" onClick={() => open({ mode: 'add' })} data-testid="secrets-add">{t('secretsAdd')}</Button>
    : <Button variant="outline" size="sm" className="shrink-0 touch-input:h-11" onClick={() => open({ mode: 'add' })} data-testid="secrets-add">{t('secretsAdd')}</Button>;
  // The shell's section has no divider: with no secrets yet, or while loading, it uses the shell's hint text
  const note = shell ? cn(SHELL_SETTINGS.hint, 'm-0') : cn('m-0 text-muted-foreground', small);
  const list = (
    <>
      {loadError && <p role="alert" className="m-0 text-sm text-destructive" data-testid="secrets-error">{loadError}</p>}
      {secrets === null ? (
        !loadError && <p className={note}>{t('loading')}</p>
      ) : secrets.length === 0 ? (
        <p className={shell ? note : cn(note, 'border-t border-border pt-3')} data-testid="secrets-empty">{t('secretsEmpty')}</p>
      ) : (
        <ul className="m-0 flex list-none flex-col divide-y divide-border border-t border-border p-0" data-testid="secrets-list">
          {secrets.map((secret) => (
            <li key={secret.name} className="flex items-center justify-between gap-3 py-1.5" data-testid="secret-row" data-secret-name={secret.name}>
              <div className="min-w-0">
                <div className={cn('truncate font-mono', small)} data-testid="secret-name">{secret.name}</div>
                <div className={cn('text-muted-foreground', shell ? 'text-xs' : 'text-[12px]')}>{t('secretsUpdatedAt', { at: formatDateTime(secret.updatedAt, locale) })}</div>
              </div>
              <DropdownMenu>
                <DropdownMenuTrigger asChild>
                  {shell ? (
                    // Touch target stays 44px; the icon's right edge lines up with this column (the add button and the About section's external-link icon)
                    <button type="button" aria-label={t('secretsActions', { name: secret.name })} className="-mr-3 flex size-11 shrink-0 items-center justify-center rounded-lg text-muted-foreground hover:bg-muted" data-testid="secret-more">
                      <MoreIcon aria-hidden className="size-5" />
                    </button>
                  ) : (
                    <button type="button" aria-label={t('secretsActions', { name: secret.name })} className="flex size-11 shrink-0 items-center justify-center rounded-lg text-xl hover:bg-muted" data-testid="secret-more">⋯</button>
                  )}
                </DropdownMenuTrigger>
                <DropdownMenuContent align="end" className="w-48" data-testid="secret-menu">
                  <DropdownMenuItem className={menuItem} onSelect={() => open({ mode: 'replace', name: secret.name })} data-testid="secret-replace">{t('secretsReplace')}</DropdownMenuItem>
                  <DropdownMenuSeparator />
                  <DropdownMenuItem variant="destructive" className={menuItem} onSelect={() => { setDeleteError(''); setDeleting(secret.name); setDeleteOpen(true); }} data-testid="secret-delete">{t('secretsDelete')}</DropdownMenuItem>
                </DropdownMenuContent>
              </DropdownMenu>
            </li>
          ))}
        </ul>
      )}
    </>
  );
  const dialogs = (
    <>
      <Dialog open={editOpen} onOpenChange={(o) => { if (!o && !busy) close(); }}>
        <DialogContent showCloseButton={false} data-testid="secret-dialog">
          <DialogHeader>
            <DialogTitle>{editing.mode === 'replace' ? t('secretsReplaceTitle', { name: editing.name }) : t('secretsAddTitle')}</DialogTitle>
            <DialogDescription>{t(editing.mode === 'replace' ? 'secretsReplaceDescription' : 'secretsAddDescription')}</DialogDescription>
          </DialogHeader>
          <form className="flex flex-col gap-4" onSubmit={(e) => { e.preventDefault(); void save(); }}>
            {editing.mode === 'add' && (
              <label className="flex flex-col gap-1.5">
                <span className="text-sm font-medium">{t('secretsName')}</span>
                <Input
                  value={name}
                  onChange={(e) => setName(e.target.value)}
                  placeholder="GITHUB_TOKEN"
                  className="font-mono"
                  autoComplete="off"
                  autoCapitalize="characters"
                  autoCorrect="off"
                  spellCheck={false}
                  maxLength={128}
                  aria-invalid={nameInvalid || undefined}
                  disabled={busy}
                  data-testid="secret-name-input"
                />
                <span className={`text-xs ${nameInvalid ? 'text-destructive' : 'text-muted-foreground'}`} data-testid="secret-name-hint">
                  {nameExists ? t('secretsNameExists') : t('secretsNameHint')}
                </span>
              </label>
            )}
            <label className="flex flex-col gap-1.5">
              <span className="text-sm font-medium">{t('secretsValue')}</span>
              {/* Multi-line (values like PEM contain newlines) and masked; the name includes secret, so review recordings and event logs only keep asterisks */}
              <Textarea
                name="secret-value"
                value={value}
                onChange={(e) => setValue(e.target.value)}
                placeholder={t('secretsValuePlaceholder')}
                className="max-h-48 min-h-20 resize-none overflow-y-auto font-mono [-webkit-text-security:disc]"
                autoComplete="off"
                autoCapitalize="off"
                autoCorrect="off"
                spellCheck={false}
                aria-invalid={tooLarge || undefined}
                disabled={busy}
                data-testid="secret-value-input"
              />
              <span className={`text-xs ${tooLarge ? 'text-destructive' : 'text-muted-foreground'}`} data-testid="secret-value-hint">{t('secretsValueHint')}</span>
            </label>
            {formError && <p role="alert" className="m-0 text-sm text-destructive" data-testid="secret-form-error">{formError}</p>}
            <DialogFooter>
              <Button type="button" variant="outline" onClick={close} disabled={busy} data-testid="secret-cancel">{t('cancel')}</Button>
              <Button type="submit" disabled={!canSave} data-testid="secret-save">{t('save')}</Button>
            </DialogFooter>
          </form>
        </DialogContent>
      </Dialog>

      <Dialog open={deleteOpen} onOpenChange={(o) => { if (!o && !busy) setDeleteOpen(false); }}>
        <DialogContent showCloseButton={false} data-testid="secret-delete-dialog">
          <DialogHeader>
            <DialogTitle>{t('secretsDeleteTitle', { name: deleting })}</DialogTitle>
            <DialogDescription>{t('secretsDeleteDescription')}</DialogDescription>
          </DialogHeader>
          {deleteError && <p role="alert" className="m-0 text-sm text-destructive" data-testid="secret-delete-error">{deleteError}</p>}
          <DialogFooter>
            <Button variant="outline" onClick={() => setDeleteOpen(false)} disabled={busy} data-testid="secret-delete-cancel">{t('cancel')}</Button>
            <Button variant="destructive" onClick={() => void remove()} disabled={busy} data-testid="secret-delete-confirm">{t('secretsDelete')}</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </>
  );

  if (shell) {
    return (
      <div className={SHELL_SETTINGS.section} data-testid="secrets-section" data-surface="shell">
        <h3>{t('secretsTitle')}</h3>
        <div className="flex flex-col gap-3">
          <div className="flex items-center justify-between gap-4">
            <p className={cn(SHELL_SETTINGS.hint, 'm-0')}>{t('secretsDescription')}</p>
            {addButton}
          </div>
          {list}
        </div>
        {dialogs}
      </div>
    );
  }
  // With a list, the bottom padding matches "About" at pb-3: the row's ... button already has vertical padding
  return (
    <section className={cn('flex flex-col gap-3 rounded-[12px] bg-card p-5 shadow-[var(--shadow-s)]', secrets?.length && 'pb-3')} data-testid="secrets-section">
      <div className="flex items-center justify-between gap-3">
        <div className="min-w-0">
          <h2 className="text-[15px] font-semibold">{t('secretsTitle')}</h2>
          <p className="mt-1 text-[13px] text-muted-foreground">{t('secretsDescription')}</p>
        </div>
        {addButton}
      </div>
      {list}
      {dialogs}
    </section>
  );
}
