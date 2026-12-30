import { useEffect, useState } from 'react';
import { useTranslation } from '../../i18n/react';
import { Button } from '../../shell';
import type { BoxAwake, WakeWait } from '../../lib/boxWake';

// The texts for what control is doing with the box (WakeWait.doing); resuming it where it was has the plain waking text.
const DOING_KEYS: Partial<Record<NonNullable<WakeWait['doing']>, [title: string, detail: string]>> = {
  freezing: ['boxFreezing', 'boxFreezingElapsed'],
  moving: ['boxMoving', 'boxMovingElapsed'],
  restoring: ['boxRestoringArchived', 'boxRestoringArchivedElapsed'],
};

// BoxWaking: the panel shown while a box wakes (useBoxAwake's state): what it is waiting for (the box still going to sleep,
// thawing or moving to another host, a host being added, no host able to run this box, the phone coming back) and for how many seconds
// (ticking every second, so it visibly stays alive); if it can't be woken, the reason and a retry. Nothing is required of
// the person: it switches to the box's screen by itself when ready.
// frozen and not waking: the person left this page untouched for a long time, check-ins stopped and the box froze as usual;
// a click wakes it again. Archived boxes say they are being restored from the cold snapshot (a minute or two).
export function BoxWaking({ awake, frozen, className = '' }: { awake: BoxAwake; frozen: boolean; className?: string }) {
  const { t } = useTranslation();
  const { wait, error, retry } = awake;
  const [, setTick] = useState(0);
  useEffect(() => {
    if (!wait) return;
    const timer = window.setInterval(() => setTick((value) => value + 1), 1000);
    return () => window.clearInterval(timer);
  }, [wait]);
  const box = `flex flex-col items-center justify-center gap-2 p-6 text-center ${className}`;
  if (error) {
    return <div role="alert" className={box} data-testid="box-wake-error">
      <p className="max-w-sm text-sm">{t(error)}</p>
      <Button variant="outline" className="mt-2 h-11 px-5" onClick={retry}>{t('reviewWakeRetry')}</Button>
    </div>;
  }
  if (!wait) {
    if (!frozen) return null;
    return <div role="status" className={box} data-testid="box-asleep">
      <p className="text-base font-medium">{t('boxAsleep')}</p>
      <Button variant="outline" className="mt-2 h-11 px-5" onClick={retry} data-testid="box-wake">{t('boxWakeNow')}</Button>
    </div>;
  }
  const seconds = Math.max(1, Math.round((Date.now() - wait.since) / 1000));
  const phone = wait.phone === 'android' ? 'boxWakingPhoneAndroid' : 'boxWakingPhoneIos';
  const [title, detail] = wait.host === 'adding' ? ['reviewWakingHostAdding', 'reviewWakingHostAddingElapsed']
    : wait.host === 'none' ? ['reviewWakingNoHost', 'reviewWakingNoHostDetail']
    : wait.phase === 'phone' ? [phone, 'boxWakingPhoneElapsed']
    : (wait.doing && DOING_KEYS[wait.doing]) || ['reviewWakingBox', 'reviewWakingElapsed'];
  return <div role="status" className={box} data-testid="box-waking" data-phase={wait.phase} data-doing={wait.doing} data-host={wait.host || undefined}>
    <p className="text-base font-medium">{t(title)}</p>
    <p className="max-w-sm text-sm text-muted-foreground">{t(detail, { seconds })}</p>
  </div>;
}
