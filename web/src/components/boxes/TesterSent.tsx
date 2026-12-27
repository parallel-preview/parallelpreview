import { useEffect, useState } from 'react';
import { useTranslation } from '../../i18n/react';
import { Button, Input } from '../../shell';
import { loginUrl } from '../../shell';
import { publicSitePageReturnPath } from '../../shell';
import { api } from '../../api/client';
import type { CashAccount } from '../../api/types';
import type { TesterReceipt } from '../../lib/reports';
import { deviceAccountToken } from '../../lib/reportSender';
import { savePendingClaim } from '../../lib/testerClaims';

// TesterSent — after a report is sent through a link sent out for testing: the report has reached the person who sent the test. Points rewards are claimed by signing in (recorded right away if this device is signed in),
// cash rewards ask for account name, bank and account number (visible only once the sender accepts); with no reward, it ends here.

export function TesterSent({ boxId, token, tester }: { boxId: string; token: string; tester: TesterReceipt }) {
  const { t } = useTranslation();
  if (tester.rewardKind === 'points') return <ClaimPoints boxId={boxId} token={token} tester={tester} />;
  if (tester.rewardKind === 'cash') return <LeaveAccount boxId={boxId} token={token} tester={tester} />;
  return <p className="text-sm text-muted-foreground" data-testid="tester-sent">{t('testerSentNone')}</p>;
}

function ClaimPoints({ boxId, token, tester }: { boxId: string; token: string; tester: TesterReceipt }) {
  const { t } = useTranslation();
  const account = deviceAccountToken();
  const [state, setState] = useState<'idle' | 'claiming' | 'claimed' | 'failed'>(account ? 'claiming' : 'idle');
  useEffect(() => {
    if (!account) return;
    api.claimTesterPoints(token, boxId, tester.id, tester.claim, account).then(() => setState('claimed'), () => setState('failed'));
  }, [account, token, boxId, tester.id, tester.claim]);
  const login = () => {
    savePendingClaim({ boxId, testerId: tester.id, claim: tester.claim });
    window.location.assign(loginUrl(publicSitePageReturnPath()));
  };
  return <div className="flex flex-col gap-2" data-testid="tester-sent">
    <p className="text-sm">{t('testerSentPoints', { amount: tester.rewardAmount })}</p>
    <p className="text-xs text-muted-foreground">{t('testerPointsWhere')}</p>
    {state === 'claimed' ? <p className="text-sm text-muted-foreground" role="status">{t('testerClaimed')}</p>
      : state === 'claiming' ? null
      : <>
        {state === 'failed' && <p className="text-sm text-amber-700 dark:text-amber-300" role="status">{t('testerClaimFailed')}</p>}
        <Button className="mt-2 h-11" onClick={login} data-testid="tester-claim-login">{t('testerClaimLogin')}</Button>
      </>}
  </div>;
}

function LeaveAccount({ boxId, token, tester }: { boxId: string; token: string; tester: TesterReceipt }) {
  const { t } = useTranslation();
  const [account, setAccount] = useState<CashAccount>({ name: '', bank: '', number: '' });
  const [state, setState] = useState<'idle' | 'saving' | 'saved' | 'failed'>('idle');
  const ready = !!(account.name.trim() && account.bank.trim() && account.number.trim());
  const save = async () => {
    if (!ready || state === 'saving') return;
    setState('saving');
    try { await api.saveTesterAccount(token, boxId, tester.id, tester.claim, account); setState('saved'); } catch { setState('failed'); }
  };
  if (state === 'saved') return <p className="text-sm text-muted-foreground" role="status" data-testid="tester-sent">{t('testerAccountSaved', { amount: tester.rewardAmount })}</p>;
  const field = (key: keyof CashAccount, label: string) => <label className="flex flex-col gap-1.5">
    <span className="text-xs">{label}</span>
    <Input className="h-11 rounded-xl border-transparent bg-muted" value={account[key]} autoComplete="off" disabled={state === 'saving'}
      onChange={(e) => setAccount((value) => ({ ...value, [key]: e.target.value }))} data-testid={`tester-account-${key}`} />
  </label>;
  return <div className="flex flex-col gap-3" data-testid="tester-sent">
    <p className="text-sm">{t('testerSentCash', { amount: tester.rewardAmount })}</p>
    {field('name', t('publishAccountName'))}
    {field('bank', t('publishAccountBank'))}
    {field('number', t('publishAccountNumber'))}
    {state === 'failed' && <p className="text-sm text-amber-700 dark:text-amber-300" role="status">{t('testerAccountFailed')}</p>}
    <Button className="h-11" disabled={!ready || state === 'saving'} onClick={() => void save()} data-testid="tester-account-save">{t('testerSend')}</Button>
    <p className="text-xs text-muted-foreground">{t('testerAccountPrivacy')}</p>
  </div>;
}
