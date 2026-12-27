// @vitest-environment jsdom
// The receipt only says where the feedback went and what happens next; it never asks the reader to go anywhere, type anything or tell anyone.
import { act, createElement } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { ReportReceiptStatus } from '../../../src/lib/useReportReceipt';

const receipt = vi.hoisted(() => ({ live: { unavailable: false } as { status?: ReportReceiptStatus; unavailable: boolean } }));
// The SDK (host) initializes the platform's i18n on load and needs react-i18next's other exports: replace only useTranslation
vi.mock('../../../src/i18n/react', async (importOriginal) => ({ ...(await importOriginal<object>()), useTranslation: () => ({ t: (key: string) => key, i18n: { language: 'en' } }) }));
vi.mock('../../../src/lib/useReportReceipt', () => ({ useReportReceipt: () => receipt.live }));

let root: Root;
let container: HTMLDivElement;
beforeEach(() => {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  container = document.createElement('div');
  document.body.append(container);
  root = createRoot(container);
});
afterEach(async () => {
  await act(async () => root.unmount());
  container.remove();
  vi.unstubAllGlobals();
});

const sent = { id: 'b9d4cd8b-6f99-4b3f-9a5b-3f71569d8b4e', at: '2026-10-20T09:56:20Z', deliveredAt: null, text: '', noteCount: 1, recordingCount: 0 };
const queued: ReportReceiptStatus = { reportId: sent.id, reportedAt: sent.at, deliveredAt: null, dispatchState: 'queued' };
const delivered = '2026-11-19T02:01:00Z';

async function shown(status: ReportReceiptStatus | undefined, { byOther = false, unavailable = false } = {}) {
  receipt.live = { status, unavailable };
  const { ReportDelivery } = await import('../../../src/components/boxes/ReportDelivery');
  await act(async () => root.render(createElement(ReportDelivery, { receipt: sent, target: { kind: 'box', id: 'uf8lrpr7fjcj' }, byOther })));
  return {
    title: container.querySelector('[role="status"]')?.textContent,
    next: container.querySelector('[data-testid="report-next"]')?.textContent,
    open: container.querySelector('[data-testid="report-open-conversation"]')?.textContent,
  };
}
const tone = () => container.querySelector('[role="status"]')?.className.match(/bg-(amber|green|muted)/)?.[1];

describe('report receipt before and after the AI gets the feedback', () => {
  it('says how far the feedback got and what happens next, on orange until the AI has it', async () => {
    const saved = { title: 'reportAwaitingAI', next: 'reviewPublicSentNext', open: undefined };
    expect(await shown(queued)).toEqual(saved);
    expect(tone()).toBe('amber');
    expect(await shown({ ...queued, dispatchState: 'leased' })).toEqual(saved);
    expect(await shown(queued, { byOther: true })).toEqual(saved);
    expect(await shown({ ...queued, dispatchState: 'host_accepted', deliveredAt: delivered })).toEqual({ ...saved, title: 'reportDispatched' });
    expect(tone()).toBe('amber');
    expect(await shown(undefined, { unavailable: true })).toEqual({ ...saved, title: 'reportReceiptUnknown' });
    expect(tone()).toBe('amber');
  });
  it('says the AI has it once it does, the same way whether or not it has read it yet', async () => {
    expect(await shown({ ...queued, dispatchState: 'tool_delivered', deliveredAt: delivered })).toEqual({ title: 'reportReceived', next: 'reportReceivedNext', open: undefined });
    expect(tone()).toBe('green');
    expect(await shown({ ...queued, dispatchState: 'read', deliveredAt: delivered })).toEqual({ title: 'reportReceived', next: 'reportReceivedNext', open: undefined });
  });
  it('waits for Codex like any AI, with no button to open a conversation', async () => {
    expect(await shown({ ...queued, conversation: { client: 'codex', cardOpen: false } })).toEqual({ title: 'reportAwaitingAI', next: 'reviewPublicSentNext', open: undefined });
  });
  it('never asks anyone to tell the AI or go back and write something', async () => {
    for (const status of [queued, { ...queued, conversation: { client: 'chatgpt', cardOpen: false } }, { ...queued, conversation: { client: 'toffu', cardOpen: false } }]) {
      for (const byOther of [false, true]) {
        await shown(status, { byOther });
        expect(container.textContent).not.toMatch(/Notify|BackTo|HostInactive|Unknown|tell-owner/);
      }
    }
  });
});

describe('report receipt when a feedback card in a remote AI conversation brings the feedback back', () => {
  const card = (cardOpen: boolean, sentAt?: string) => ({ ...queued, conversation: { client: 'chatgpt', cardOpen, ...(sentAt ? { sentAt } : {}) } });
  it('says what happens next, then that the open conversation takes it in, with a button to open ChatGPT for the person who asked', async () => {
    expect(await shown(card(false))).toEqual({ title: 'reportAwaitingAI', next: 'reviewPublicSentNext', open: 'reportOpenConversation' });
    expect(tone()).toBe('amber');
    expect(container.querySelector('[data-testid="report-open-conversation-block"]')?.textContent).toBe('reportCardWaitingHintreportOpenConversation');
  });
  it('gives someone with the link only the status and what happens next, since they cannot open that conversation', async () => {
    expect(await shown(card(false), { byOther: true })).toEqual({ title: 'reportAwaitingAI', next: 'reviewPublicSentNext', open: undefined });
    expect(container.textContent).not.toContain('reportCardWaitingHint');
  });
  it('says the open card is sending it, then that it reached the conversation, then that the AI got it', async () => {
    expect(await shown(card(true))).toEqual({ title: 'reportCardSendingTitle', next: 'reportCardSendingHint', open: undefined });
    expect(tone()).toBe('muted');
    expect(await shown(card(true, '2026-11-19T02:00:00Z'))).toEqual({ title: 'reportCardSentTitle', next: 'reportCardSentHint', open: undefined });
    expect(tone()).toBe('green');
    expect(await shown({ ...card(true, '2026-11-19T02:00:00Z'), dispatchState: 'tool_delivered', deliveredAt: delivered })).toEqual({ title: 'reportReceived', next: 'reportReceivedNext', open: undefined });
  });
  it('has no button for a client it cannot open', async () => {
    expect(await shown({ ...queued, conversation: { client: 'toffu', cardOpen: false } })).toEqual({ title: 'reportAwaitingAI', next: 'reviewPublicSentNext', open: undefined });
  });
});

describe('what the receipt says the report holds', () => {
  it('leaves out what the report does not have', async () => {
    const { reportContents } = await import('../../../src/components/boxes/ReportDelivery');
    const t = (key: string, values?: Record<string, unknown>) => `${key}:${values?.count}`;
    expect(reportContents(t, 2, 1)).toBe('reportNotesCount:2 · reportRecordingsCount:1');
    expect(reportContents(t, 0, 1)).toBe('reportRecordingsCount:1');
    expect(reportContents(t, 3, 0)).toBe('reportNotesCount:3');
    expect(reportContents(t, 0, 0)).toBe('');
  });
});

describe('a report sent with a publish link', () => {
  const render = async (rewardKind: 'none' | 'points' | 'cash') => {
    receipt.live = { unavailable: true };
    const { ReportDelivery } = await import('../../../src/components/boxes/ReportDelivery');
    const tester = { id: 'tst_1', claim: 'c', rewardKind, rewardAmount: 50 };
    await act(async () => root.render(createElement(ReportDelivery, { receipt: { ...sent, tester }, target: { kind: 'box', id: 'uf8lrpr7fjcj' }, byOther: true })));
    return { title: container.querySelector('[role="status"]')?.textContent, next: container.querySelector('[data-testid="report-next"]')?.textContent };
  };
  it('says it reached the person who sent the test, not the AI, and what the reward is', async () => {
    expect(await render('points')).toEqual({ title: 'testerSentNone', next: 'testerSentPoints' });
    expect(tone()).toBe('green');
    expect(await render('cash')).toEqual({ title: 'testerSentNone', next: 'testerSentCash' });
    expect(await render('none')).toEqual({ title: 'testerSentNone', next: undefined });
  });
});
