import { useMemo } from 'react';
import { useTranslation } from '../../i18n/react';
import { BoxCard } from './BoxCard';
import { bookingShot, monthlyReportShot } from '../../lib/exampleShots';
import type { BoxSummary } from '../../api/types';

// GuestExamples: two examples for signed-out visitors of the public tool page: what a version the AI hands over looks like and where it lines up.
// The list's own card (BoxCard's example), drawn on screen only: nobody's box, with no buttons and nothing to open.
// Signed-in people and the app itself never see them (guest in pages/BoxesPage.tsx).
export function GuestExamples({ now }: { now: number }) {
  const { t } = useTranslation();
  const shots = useMemo(() => ({
    booking: bookingShot({ title: t('boxesExampleBookingShotTitle'), next: t('boxesExampleBookingShotNext') }),
    report: monthlyReportShot({
      title: t('boxesExampleReportShotTitle'), total: t('boxesExampleReportShotTotal'),
      rows: ['Food', 'Transport', 'Fun'].map((row) => ({ name: t(`boxesExampleReportShot${row}`), amount: t(`boxesExampleReportShot${row}Amount`) })),
    }),
  }), [t]);
  const handedOver = (id: string, name: string, goal: string, clientName: string, minutesAgo: number, shotUrl: string): BoxSummary => {
    const at = new Date(now - minutesAgo * 60_000).toISOString();
    return {
      id, name, goal, clientName, status: 'ready', lifecycle: '', sceneUrl: '', takeoverUrl: '', size: 1, createdAt: at,
      review: { id, what: '', url: '', shotUrl, createdAt: at }, waiting: { kind: 'review', at },
    };
  };
  const examples = [
    handedOver('example-booking', t('boxesExampleBookingName'), t('boxesExampleBookingGoal'), 'claude', 5, shots.booking),
    handedOver('example-report', t('boxesExampleReportName'), t('boxesExampleReportGoal'), 'codex', 42, shots.report),
  ];
  return (
    <section className="flex flex-col gap-3" data-testid="boxes-examples">
      <h2 className="m-0 px-1 text-[15px] font-medium">{t('boxesExampleTitle')}</h2>
      <ul className="m-0 flex list-none flex-col gap-3 p-0">
        {examples.map((box) => <BoxCard key={box.id} box={box} now={now} example />)}
      </ul>
    </section>
  );
}
