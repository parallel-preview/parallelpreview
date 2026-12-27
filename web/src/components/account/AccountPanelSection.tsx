import { useEffect, type ReactNode } from 'react';
import { I18nextProvider } from '../../i18n/react';
import { i18n } from '../../i18n/config';
import { updateMemberSession, useAuthStore } from '../../stores/authStore';

// A page placed inside the shell's account area: the title and scrolling belong to the shell; the shell's
// account isn't under the home page, so this wraps ParallelPreview's translations itself.
// This page may open before the home page (e.g. the account is opened in the host app before ParallelPreview's home page has
// been opened), so the sign-in state is connected here first; nothing inside renders until then
// (ParallelPreview requests without a token count as signed out, and billing signs out on a 401). className is the outer frame
// (under the shell's usage overview it follows the shell's gap-5 spacing).
export function AccountPanelSection({ testId, className = 'flex flex-col gap-4', children }: { testId: string; className?: string; children: (token: string) => ReactNode }) {
  const token = useAuthStore((s) => s.session?.token);
  useEffect(() => {
    if (!token) updateMemberSession();
  }, [token]);
  return (
    <I18nextProvider i18n={i18n}>
      <div className={className} data-testid={testId}>
        {token && children(token)}
      </div>
    </I18nextProvider>
  );
}
