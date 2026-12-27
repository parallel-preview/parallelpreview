// Reports on a design always go to the design API (including the draft card on the box page), and receipts are read from the design too; handovers go to the box.
// Signed-out people can still send: the request carries this device's guest id and name; with a handover link on a signed-in device it also carries that account.
import { afterEach, describe, expect, it, vi } from 'vitest';

const h = vi.hoisted(() => ({ apiRequest: vi.fn(), finish: vi.fn() }));
vi.mock('../../src/shell', async (original) => ({
  ...(await original<object>()),
  shellConfig: { apiOrigin: 'https://api.example', appOrigin: 'https://app.example.com', appHosts: ['app.example.com'], environment: 'dev' },
  getAppInfo: () => ({ version: 'test' }),
  readReportDraft: async () => ({ id: 'b9d4cd8b-6f99-4b3f-9a5b-3f71569d8b4e', reviewId: 'dsn_old', text: '', notes: [], recordings: [] }),
  finishSentReportDraft: h.finish,
}));
vi.mock('../../src/host/api', () => ({ apiRequest: h.apiRequest, isLoggedIn: () => true, apiBase: () => 'https://api.example', environment: () => 'dev' }));
vi.mock('../../src/i18n/config', () => ({ i18n: { t: (key: string) => key } }));
vi.mock('../../src/stores/authStore', () => ({ updateMemberSession: vi.fn() }));
vi.mock('../../src/lib/clientLog', () => ({ reportError: vi.fn() }));

const { sendReport } = await import('../../src/lib/reports');
const { setGuestName } = await import('../../src/lib/reportSender');
const { readReportReceiptStatus } = await import('../../src/lib/useReportReceipt');
const { api } = await import('../../src/api/client');

const reportId = 'b9d4cd8b-6f99-4b3f-9a5b-3f71569d8b4e';
const accepted = (receiptToken: string) => ({ ok: true, status: 200, data: { ok: true, reportId, reviewId: 'dsn_2', receiptToken } });

afterEach(() => { h.apiRequest.mockReset(); h.finish.mockReset(); });

describe('design reports', () => {
  it('reads one design with all its versions from /v1/designs/<designId>', async () => {
    h.apiRequest.mockResolvedValue({ ok: true, status: 200, data: { designs: [] } });
    await api.design('member', 'dsg_abc');
    expect(h.apiRequest).toHaveBeenCalledWith(expect.objectContaining({ url: 'https://api.example/v1/designs/dsg_abc', method: 'GET' }));
  });

  it('sends a design report to /v1/designs/<designId>/reports with the version as reviewId', async () => {
    h.apiRequest.mockResolvedValue(accepted(`rr1.dsg_abc.${reportId}.1.sig`));
    const receipt = await sendReport('member', { kind: 'design', id: 'dsg_abc' }, 'owner:dsg_abc', 'dsn_2', 'make the button bigger');
    const call = h.apiRequest.mock.calls[0][0];
    expect(call).toMatchObject({ url: 'https://api.example/v1/designs/dsg_abc/reports', method: 'POST' });
    expect(JSON.parse(call.form.get('report'))).toMatchObject({ id: reportId, reviewId: 'dsn_2', text: 'make the button bigger' });
    expect(receipt).toMatchObject({ id: reportId, designId: 'dsg_abc', receiptToken: `rr1.dsg_abc.${reportId}.1.sig` });
    expect(receipt.boxId).toBeUndefined();
    expect(h.finish).toHaveBeenCalledWith('owner:dsg_abc', reportId, expect.any(Function));
  });

  it('keeps sending a box report (handoff) to the box', async () => {
    h.apiRequest.mockResolvedValue(accepted(`rr1.uf8lrpr7fjcj.${reportId}.1.sig`));
    const receipt = await sendReport('member', { kind: 'box', id: 'uf8lrpr7fjcj' }, 'owner:uf8lrpr7fjcj', 'rev_1');
    expect(h.apiRequest.mock.calls[0][0].url).toBe('https://api.example/v1/boxes/uf8lrpr7fjcj/reports');
    expect(receipt.boxId).toBe('uf8lrpr7fjcj');
  });

  it('sends a design report without signing in as this device\'s guest, straight to the design', async () => {
    const stored = new Map<string, string>();
    setGuestName('小明');
    vi.stubGlobal('localStorage', { getItem: (k: string) => stored.get(k) ?? null, setItem: (k: string, v: string) => { stored.set(k, v); }, removeItem: (k: string) => { stored.delete(k); } });
    const fetch = vi.fn(async () => new Response(JSON.stringify({ ok: true, reportId, reviewId: 'dsn_2', receiptToken: `rr1.dsg_abc.${reportId}.1.sig` }), { status: 200 }));
    vi.stubGlobal('fetch', fetch);
    try {
      const receipt = await sendReport('', { kind: 'design', id: 'dsg_abc' }, 'guest:dsg_abc', 'dsn_2', 'too small');
      const [url, init] = fetch.mock.calls[0] as unknown as [string, RequestInit];
      expect(url).toBe('https://api.example/v1/designs/dsg_abc/reports');
      expect(new Headers(init.headers).get('Authorization')).toBeNull();
      const sent = JSON.parse((init.body as FormData).get('report') as string);
      expect(sent.from).toEqual({ guestId: stored.get('psbx.guestId'), name: '小明' });
      expect(sent.from.guestId).toMatch(/^[a-f0-9]{32}$/);
      expect((init.body as FormData).get('account')).toBeNull();
      expect(h.apiRequest).not.toHaveBeenCalled();
      expect(receipt.receiptToken).toBe(`rr1.dsg_abc.${reportId}.1.sig`);
    } finally { setGuestName(''); vi.unstubAllGlobals(); }
  });

  it('leaves who sent it to the server for a signed-in member', async () => {
    h.apiRequest.mockResolvedValue(accepted(`rr1.dsg_abc.${reportId}.1.sig`));
    await sendReport('member', { kind: 'design', id: 'dsg_abc' }, 'owner:dsg_abc', 'dsn_2', 'x');
    const form = h.apiRequest.mock.calls[0][0].form as FormData;
    expect(JSON.parse(form.get('report') as string).from).toBeUndefined();
    expect(form.get('account')).toBeNull();
  });

  it('adds the account signed in on this device to a report sent through a review link', async () => {
    const stored = new Map<string, string>([['accessToken', 'member-token']]);
    vi.stubGlobal('localStorage', { getItem: (k: string) => stored.get(k) ?? null, setItem: (k: string, v: string) => { stored.set(k, v); }, removeItem: (k: string) => { stored.delete(k); } });
    const fetch = vi.fn(async () => new Response(JSON.stringify({ ok: true, reportId, reviewId: 'rev_1', receiptToken: `rr1.uf8lrpr7fjcj.${reportId}.1.sig` }), { status: 200 }));
    vi.stubGlobal('fetch', fetch);
    try {
      const link = 'rv1.uf8lrpr7fjcj.rev_1.1900000000.sig';
      await sendReport(link, { kind: 'box', id: 'uf8lrpr7fjcj' }, 'review-uf8lrpr7fjcj:uf8lrpr7fjcj', 'rev_1');
      const [, init] = fetch.mock.calls[0] as unknown as [string, RequestInit];
      expect(new Headers(init.headers).get('Authorization')).toBe(`Bearer ${link}`);
      expect((init.body as FormData).get('account')).toBe('member-token');
      expect(JSON.parse((init.body as FormData).get('report') as string).from.guestId).toMatch(/^[a-f0-9]{32}$/);
    } finally { vi.unstubAllGlobals(); }
  });

  it('reads the receipt of a design report from the design', async () => {
    h.apiRequest.mockResolvedValue({ ok: true, status: 200, data: { reportId, reportedAt: '2026-10-25T09:00:00Z', deliveredAt: null, dispatchState: 'queued' } });
    const token = `rr1.dsg_abc.${reportId}.1.sig`;
    const status = await readReportReceiptStatus({ kind: 'design', id: 'dsg_abc' }, reportId, token);
    expect(status?.dispatchState).toBe('queued');
    expect(h.apiRequest).toHaveBeenCalledWith(expect.objectContaining({
      url: `https://api.example/v1/designs/dsg_abc/reports/${reportId}/receipt`, method: 'GET', anonymous: true, headers: { Authorization: `Bearer ${token}` },
    }));
  });
});
