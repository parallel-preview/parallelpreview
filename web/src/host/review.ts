// Source of images the report section attaches itself (photos, files, paste).
// ReportSource.kind only includes 'attachment' in SDK type files regenerated from a newer host app; until the publishing build uses those,
// the plugin casts here so it builds. After that, remove this and write { kind: 'attachment', label } and source.kind === 'attachment' directly.
import type { ReportSource } from '../shell';

export const attachmentSource = (label: string): ReportSource => ({ kind: 'attachment', label }) as unknown as ReportSource;
export const isAttachment = (source: ReportSource): boolean => (source.kind as string) === 'attachment';
