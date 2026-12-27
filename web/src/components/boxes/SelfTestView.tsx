import { useTranslation } from '../../i18n/react';
import { lookStyle, type SelfTest, type SelfTestStep } from '../../lib/selfTest';
import { LOOK_GREEN } from '../../theme';

// SelfTestView — the AI section of the box page: the AI's own test before handing over, laid out like the handover's long image, the same on phones and computers.
// At the top is what this run tests and how it was recorded (plus a line explaining the green boxes when there are any); below, one row per step: the step's screenshot on the left (with the area to look at boxed in green), and on the right a green "Step N", a bold title and one to three paragraphs.
// Tapping a screenshot opens the whole set enlarged (onOpenStep; BoxDetailPage opens MediaViewer with testSet), with left/right switching and page dots below.
export function SelfTestView({ test, onOpenStep }: { test: SelfTest; onOpenStep: (step: SelfTestStep) => void }) {
  const { t } = useTranslation();
  const title = test.title || t('selfTestTitle');
  // When there are green boxes, add a line under "how it was recorded" explaining them (same as the handover's long image)
  const boxed = test.steps.some((step) => step.looks.length > 0);

  return <section className="flex flex-col" data-testid="self-test">
    <h3 className="break-words text-[18px] font-semibold leading-snug sm:text-[24px]">{title}</h3>
    {(test.setup || boxed) && <p className="mt-1.5 break-words text-xs leading-5 text-muted-foreground sm:text-sm sm:leading-6" data-testid="self-test-setup">
      {test.setup}{test.setup && boxed && <br />}{boxed && t('selfTestLookHint')}
    </p>}
    {test.steps.length === 0
      ? <p className="mt-3 text-sm text-muted-foreground">{t('selfTestNoSteps')}</p>
      : <ol className="mt-4 flex flex-col sm:mt-6" aria-label={title}>
        {test.steps.map((step, i) => <li key={step.index} className="grid grid-cols-[minmax(0,5fr)_minmax(0,7fr)] gap-3 border-t border-border py-4 sm:gap-7 sm:py-6" data-testid="self-test-step">
          <button type="button" onClick={() => onOpenStep(step)} aria-label={t('selfTestOpenStep', { n: i + 1 })}
            className="relative block self-start overflow-hidden border border-border bg-muted focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-primary"
            data-testid="self-test-shot">
            <img src={step.image} alt="" loading="lazy" decoding="async" className="block h-auto w-full"
              style={step.width && step.height ? { aspectRatio: `${step.width} / ${step.height}` } : undefined} />
            {step.looks.map((look, j) => <span key={j} aria-hidden className="pointer-events-none absolute border-2" style={{ ...lookStyle(look), borderColor: LOOK_GREEN }} data-testid="self-test-look" />)}
          </button>
          <div className="min-w-0">
            <p className="text-[13px] font-semibold leading-5 sm:text-[15px] sm:leading-6" style={{ color: LOOK_GREEN }}>{t('selfTestStep', { n: i + 1 })}</p>
            <h4 className="mt-1 break-words text-[15px] font-semibold leading-snug sm:mt-1.5 sm:text-[22px]">{step.title}</h4>
            {step.text.map((para, j) => <p key={j} className="mt-2 break-words text-[13px] leading-5 sm:mt-3 sm:text-[17px] sm:leading-7">{para}</p>)}
          </div>
        </li>)}
      </ol>}
  </section>;
}
