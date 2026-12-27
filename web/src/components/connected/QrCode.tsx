import { useMemo } from 'react';
import qrcode from 'qrcode-generator';

// QR codes are always black dots on white with a four-module quiet zone, even in dark theme, so phone cameras scan them reliably
export function QrCode({ value, label, testId }: { value: string; label: string; testId?: string }) {
  const { size, path } = useMemo(() => {
    const qr = qrcode(0, 'M');
    qr.addData(value);
    qr.make();
    const count = qr.getModuleCount();
    let d = '';
    for (let row = 0; row < count; row++) {
      for (let col = 0; col < count; col++) {
        if (qr.isDark(row, col)) d += `M${col + 4} ${row + 4}h1v1h-1z`;
      }
    }
    return { size: count + 8, path: d };
  }, [value]);
  return <svg viewBox={`0 0 ${size} ${size}`} role="img" aria-label={label} data-testid={testId} data-value={value}
    className="block size-full rounded-lg bg-white" shapeRendering="crispEdges">
    <path d={path} fill="#000" />
  </svg>;
}
