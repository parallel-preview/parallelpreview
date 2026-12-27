import { useEffect } from 'react';
import { useTranslation } from '../i18n/react';
import { api } from '../api/client';
import { resolveAppLang, type AppLang } from '../i18n/config';

type LanguageApi = Pick<typeof api, 'me' | 'setLanguage'>;

// syncAccountLanguage: saves the interface language back to the account when it differs from the stored one (control's tenants.language).
// The account language decides which language speech-to-text recognizes, whether Traditional Chinese accounts get Taiwan-standard characters,
// and the language the AI writes its explanations in;
// an account with none saved ('') gets Simplified characters when speaking Chinese. Returns whether it saved.
export async function syncAccountLanguage(token: string, language: AppLang, client: LanguageApi = api): Promise<boolean> {
  const me = await client.me(token);
  if (me.tenant.language === language) return false;
  await client.setLanguage(token, language);
  return true;
}

// useAccountLanguage: the interface language comes from the app's shared language setting (this app's i18n follows it);
// it is synced to the account after sign-in and whenever the language changes.
export function useAccountLanguage(sessionToken: string | undefined) {
  const { i18n } = useTranslation();
  const language = resolveAppLang(i18n.language);
  useEffect(() => {
    if (!sessionToken) return;
    void syncAccountLanguage(sessionToken, language).catch(() => {
      // If it can't be read or saved, the account keeps its language; it syncs again next app launch or language change
    });
  }, [sessionToken, language]);
}
