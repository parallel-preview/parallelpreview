import { useState } from 'react';
import { useTranslation } from '../../i18n/react';
import { Button, iconRegistry } from '../../shell';
import { bridge, isCapacitor } from '../../lib/platform';
import { loadNative } from '../../host/native';

const CopyIcon = iconRegistry.copy;

export async function copyText(text: string): Promise<boolean> {
  const b = bridge();
  try {
    if (b) return await b.writeClipboardText(text);
    if (isCapacitor) await (await loadNative()).Clipboard.write({ string: text });
    else await navigator.clipboard.writeText(text);
    return true;
  } catch {
    return false;
  }
}

/** A block of monospace text with a copy button (the quick-start line of the empty list); breaks words only when it doesn't fit, so English words in a sentence aren't split.
 *  If beforeCopy returns false nothing is copied (guests on a public page hit the sign-in wall first). */
export function CopyBlock({ text, testId, beforeCopy }: { text: string; testId?: string; beforeCopy?: () => Promise<boolean> }) {
  const { t } = useTranslation();
  const [copied, setCopied] = useState(false);
  return (
    <div className="flex items-start gap-2 rounded-[6px] bg-muted px-3 py-2">
      <code className="min-w-0 flex-1 [overflow-wrap:anywhere] font-mono text-[12px] leading-relaxed" data-testid={testId}>{text}</code>
      <Button
        variant="outline"
        size="icon-sm"
        aria-label={t('copy')}
        title={copied ? t('copied') : t('copy')}
        onClick={async () => {
          if (beforeCopy && !(await beforeCopy())) return;
          const ok = await copyText(text);
          setCopied(ok);
          if (ok) setTimeout(() => setCopied(false), 1500);
        }}
      >
        <CopyIcon className="size-4" />
      </Button>
    </div>
  );
}
