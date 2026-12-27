import { useEffect, useRef, useState } from 'react';
import { useTranslation } from '../i18n/react';
import { Button } from '../shell';
import { api, ApiError } from '../api/client';
import { connectedPagePath } from '../lib/connectedLinks';

type Info = { clientName: string; redirectHost: string; autoConnect?: boolean };

// Local AI tools complete the connection right after sign-in; third-party remote callbacks still need the person's confirmation.
export function OAuthConsentPage({ requestId, token }: { requestId: string; token: string }) {
 const { t } = useTranslation();
 const [info, setInfo] = useState<Info | null>(null);
 const [state, setState] = useState<'loading' | 'ready' | 'gone' | 'failed' | 'sending'>('loading');
 const connection = useRef<{ requestId: string; promise: Promise<{ info: Info; redirect?: string }> } | null>(null);
 useEffect(() => {
  let cancelled = false;
  setState('loading');
  // Share the single-use request across React's development effect replay and a token refresh mid-request:
  // sending it again with the new token fails, so the new effect run follows the same request and still redirects.
  if (!connection.current || connection.current.requestId !== requestId) {
   connection.current = { requestId, promise: api.oauthRequest(token, requestId).then(async info => {
    if (info.autoConnect) {
     const { redirect } = await api.oauthConnect(token, requestId);
     return { info, redirect };
    }
    return { info };
   }) };
  }
  connection.current.promise.then(r => {
   if (cancelled) return;
   if (r.redirect) { window.location.replace(r.redirect); return; }
   setInfo(r.info); setState('ready');
  })
   .catch(e => { if (!cancelled) setState(e instanceof ApiError && e.status === 404 ? 'gone' : 'failed'); });
  return () => { cancelled = true; };
 }, [requestId, token]);
 const decide = (allow: boolean) => {
  setState('sending');
  // Pressing "Allow" first opens a new tab, which goes to the "Connected" page once connected (QR on computers, Android goes to install the app); the original tab still returns to the AI's callback, where the connection completes.
  // If a new tab can't be opened (popups blocked, inside the app), it only returns.
  const connected = allow && !window.Capacitor?.isNativePlatform?.() ? window.open('', '_blank') : null;
  api.oauthDecide(token, requestId, allow).then(r => {
   if (connected) connected.location.href = new URL(connectedPagePath(info?.clientName), window.location.origin).href;
   window.location.href = r.redirect;
  })
   .catch(e => { connected?.close(); setState(e instanceof ApiError && e.status === 404 ? 'gone' : 'failed'); });
 };
 return <div className="mx-auto flex h-full max-w-md items-center justify-center p-5" data-testid="oauth-consent">
  <section className="w-full space-y-5 rounded-xl bg-card p-6 shadow-lg">
   {state === 'loading' && <p role="status" className="text-center">{t('oauthConnecting')}</p>}
   {state === 'gone' && <p role="alert" className="text-center" data-testid="oauth-consent-gone">{t('oauthGone')}</p>}
   {state === 'failed' && <div role="alert" className="space-y-3 text-center"><p>{t('authErrorNetwork')}</p><Button variant="ghost" onClick={() => window.location.reload()}>{t('retry')}</Button></div>}
   {(state === 'ready' || state === 'sending') && info && <>
    <h1 className="m-0 text-xl font-semibold">{t('oauthTitle', { name: info.clientName })}</h1>
    <p className="m-0 text-sm leading-relaxed text-muted-foreground">{t('oauthBody')}</p>
    <p className="m-0 text-sm text-muted-foreground" data-testid="oauth-consent-host">{t('oauthReturnTo', { host: info.redirectHost })}</p>
    <p className="m-0 text-sm">{t('oauthWarning')}</p>
    <div className="flex gap-3">
     <Button className="flex-1" disabled={state === 'sending'} onClick={() => decide(true)} data-testid="oauth-allow">{t('oauthAllow')}</Button>
     <Button className="flex-1" variant="secondary" disabled={state === 'sending'} onClick={() => decide(false)} data-testid="oauth-deny">{t('oauthDeny')}</Button>
    </div>
   </>}
  </section>
 </div>;
}
