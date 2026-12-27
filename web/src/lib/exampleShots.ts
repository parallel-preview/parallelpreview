// Thumbnails for the two examples on the public page (components/boxes/GuestExamples.tsx): phone screens drawn in code, 184×300.
// A real handover's thumbnail is a screenshot of that version; an example has no product to shoot, so it is drawn as the same
// kind of picture (the card shows it as an img). The caller passes the words in the page's language.

const WIDTH = 184;
const HEIGHT = 300;
const FONT = "-apple-system, system-ui, 'PingFang TC', 'Noto Sans TC', 'Noto Sans CJK TC', sans-serif";

const escapeText = (text: string) => text.replace(/&/g, '&amp;').replace(/</g, '&lt;');

interface TextStyle { size: number; color: string; bold?: boolean; anchor?: 'start' | 'middle' | 'end' }
const text = (x: number, y: number, value: string, { size, color, bold, anchor = 'start' }: TextStyle) =>
  `<text x="${x}" y="${y}" font-size="${size}" fill="${color}" text-anchor="${anchor}"${bold ? ' font-weight="700"' : ''}>${escapeText(value)}</text>`;
const box = (x: number, y: number, width: number, height: number, radius: number, fill: string) =>
  `<rect x="${x}" y="${y}" width="${width}" height="${height}" rx="${radius}" fill="${fill}"/>`;

const phoneShot = (background: string, body: string[]) => 'data:image/svg+xml,' + encodeURIComponent(
  `<svg xmlns="http://www.w3.org/2000/svg" width="${WIDTH}" height="${HEIGHT}" viewBox="0 0 ${WIDTH} ${HEIGHT}" font-family="${FONT}">`
  + box(0, 0, WIDTH, HEIGHT, 0, background) + body.join('') + '</svg>');

/** A restaurant booking page: one of four days, one of three times, party size, next. */
export function bookingShot({ title, next }: { title: string; next: string }): string {
  const ink = '#3b2a20';
  const accent = '#a8481f';
  const days = [24, 25, 26, 27].map((day, index) => {
    const x = 14 + index * 40;
    const chosen = day === 25;
    return box(x, 48, 36, 40, 8, chosen ? accent : '#ffffff')
      + text(x + 18, 74, String(day), { size: 15, color: chosen ? '#ffffff' : ink, bold: chosen, anchor: 'middle' });
  });
  const times = ['18:00', '18:30', '19:00'].map((time, index) => {
    const y = 102 + index * 38;
    const chosen = index === 1;
    return box(14, y, 156, 32, 8, chosen ? '#f3d9c8' : '#ffffff')
      + text(92, y + 21, time, { size: 14, color: chosen ? accent : ink, bold: chosen, anchor: 'middle' });
  });
  return phoneShot('#fbf3ec', [
    text(14, 33, title, { size: 17, color: ink, bold: true }),
    ...days, ...times,
    text(34, 238, '−', { size: 18, color: accent, bold: true, anchor: 'middle' }),
    text(92, 238, '2', { size: 16, color: ink, bold: true, anchor: 'middle' }),
    text(150, 238, '+', { size: 18, color: accent, bold: true, anchor: 'middle' }),
    box(14, 254, 156, 34, 10, accent),
    text(92, 276, next, { size: 14, color: '#ffffff', bold: true, anchor: 'middle' }),
  ]);
}

/** A budgeting app's monthly report: this month's total, four weekly bars, the three biggest categories. */
export function monthlyReportShot({ title, total, rows }: { title: string; total: string; rows: { name: string; amount: string }[] }): string {
  const ink = '#16352b';
  const muted = '#4d6b60';
  const accent = '#1f7a5a';
  const bars = [44, 70, 56, 88].map((height, index) => box(18 + index * 40, 166 - height, 28, height, 5, index === 3 ? accent : '#a9d2c1'));
  const share = [0.8, 0.45, 0.25];
  const lines = rows.map((row, index) => {
    const y = 192 + index * 36;
    return text(14, y, row.name, { size: 12, color: ink })
      + text(170, y, row.amount, { size: 12, color: ink, bold: true, anchor: 'end' })
      + box(14, y + 8, 156, 6, 3, '#d5e8e0') + box(14, y + 8, Math.round(156 * share[index]), 6, 3, accent);
  });
  return phoneShot('#eef7f3', [
    text(14, 28, title, { size: 12, color: muted }),
    text(14, 56, total, { size: 22, color: ink, bold: true }),
    ...bars, ...lines,
  ]);
}
