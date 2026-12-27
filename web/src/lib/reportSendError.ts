// When sending feedback fails, say clearly which kind of failure it was and whether the draft is still there. Checks
// shape rather than class, so unit tests do not need to load the API layer.
export interface ReportSendFailure { key: string; values?: Record<string, string | number> }

export function reportSendFailure(err: unknown, guest: boolean): ReportSendFailure {
  const name = err instanceof Error ? err.name : '';
  if (name === 'ReportTooLargeError') return { key: 'reportSendTooLarge' };
  if (name === 'ReportMediaUnreadableError') return { key: 'reportSendMediaUnreadable' };
  const api = typeof err === 'object' && err !== null && typeof (err as { status?: unknown }).status === 'number'
    ? err as { status: number; code?: string; message?: string } : null;
  if (!api) {
    // fetch itself failed (Safari: TypeError: Load failed) = the request never reached the server.
    if (err instanceof TypeError) return { key: 'reportSendNetwork' };
    return { key: 'reportSendUnknown', values: { detail: err instanceof Error && err.message ? err.message : String(err) } };
  }
  const detail = `${api.code || ''} ${api.message || ''}`.toLowerCase();
  if (api.status === 0) return { key: 'reportSendNetwork' };
  if (api.status === 413 || detail.includes('exceeds')) return { key: 'reportSendTooLarge' };
  if (api.status === 401) return { key: guest ? 'reportSendReviewChanged' : 'reportSendSignIn' };
  // Links sent out for testing: all places taken, or the sender closed this test
  if (detail.includes('tester places')) return { key: 'testerFull' };
  if (api.status === 410) return { key: 'testerClosed' };
  if (api.status === 409) return { key: 'reportSendReviewChanged' };
  if (api.status === 404) return { key: 'reportSendBoxGone' };
  if (api.status === 403) return { key: guest ? 'reportSendReviewChanged' : 'reportSendForbidden' };
  if (detail.includes('report is empty')) return { key: 'reportSendEmpty' };
  if (detail.includes('unsupported report file') || detail.includes('missing attachment')) return { key: 'reportSendMediaRejected' };
  if (api.status >= 500) return { key: 'reportSendServer', values: { status: api.status } };
  return { key: 'reportSendRejected', values: { status: api.status, detail: api.message || api.code || '' } };
}
