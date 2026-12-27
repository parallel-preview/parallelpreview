import { describe, expect, it } from 'vitest';
import { reportSendFailure } from '../../src/lib/reportSendError';

const api = (status: number, error: string) => Object.assign(new Error(error), { status, code: error });
const named = (name: string) => Object.assign(new Error(name), { name });

describe('report send failure reasons', () => {
  it('tells the device-side problems apart from the network', () => {
    expect(reportSendFailure(named('ReportMediaUnreadableError'), false).key).toBe('reportSendMediaUnreadable');
    expect(reportSendFailure(named('ReportTooLargeError'), false).key).toBe('reportSendTooLarge');
    expect(reportSendFailure(new TypeError('Load failed'), false).key).toBe('reportSendNetwork');
    expect(reportSendFailure(api(0, 'network'), false).key).toBe('reportSendNetwork');
  });

  it('names what the server refused', () => {
    expect(reportSendFailure(api(400, 'invalid report or report exceeds 128 MB'), false).key).toBe('reportSendTooLarge');
    expect(reportSendFailure(api(413, 'too large'), false).key).toBe('reportSendTooLarge');
    expect(reportSendFailure(api(400, 'missing attachment file_0'), false).key).toBe('reportSendMediaRejected');
    expect(reportSendFailure(api(400, 'unsupported report file'), false).key).toBe('reportSendMediaRejected');
    expect(reportSendFailure(api(400, 'report is empty'), false).key).toBe('reportSendEmpty');
    expect(reportSendFailure(api(404, 'not found'), false).key).toBe('reportSendBoxGone');
    expect(reportSendFailure(api(403, 'forbidden'), false).key).toBe('reportSendForbidden');
    expect(reportSendFailure(api(502, 'bad gateway'), false)).toEqual({ key: 'reportSendServer', values: { status: 502 } });
    expect(reportSendFailure(api(400, 'invalid report'), false)).toEqual({ key: 'reportSendRejected', values: { status: 400, detail: 'invalid report' } });
  });

  it('keeps the sign-in and review-changed cases for members and guests', () => {
    expect(reportSendFailure(api(401, 'unauthorized'), false).key).toBe('reportSendSignIn');
    expect(reportSendFailure(api(401, 'unauthorized'), true).key).toBe('reportSendReviewChanged');
    expect(reportSendFailure(api(403, 'forbidden'), true).key).toBe('reportSendReviewChanged');
    expect(reportSendFailure(api(409, 'superseded'), false).key).toBe('reportSendReviewChanged');
  });

  it('shows anything else as it is', () => {
    expect(reportSendFailure(new Error('Report acceptance was not confirmed'), false)).toEqual({ key: 'reportSendUnknown', values: { detail: 'Report acceptance was not confirmed' } });
  });
});
