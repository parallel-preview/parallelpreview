import { describe, expect, it } from 'vitest';
import { isPublishAccessToken, isReviewAccessToken, parseReviewAccess, reviewAccessExpiresAt } from '../../src/lib/reviewAccess';
import { parseRoute } from '../../src/lib/router';
import { reportSendFailure } from '../../src/lib/reportSendError';
import { publishSummary } from '../../src/components/boxes/PublishSheet';
import type { Publish } from '../../src/api/types';

// Publishing for testers: the testers' link (pb1) uses the same guest page as a handover link, without expiry; the publisher's results page has its own URL;
// a failed submit says the slots are full or the test is closed.

const pb1 = 'pb1.box123.pub_abc.c2lnbmF0dXJl';

describe('publish test link', () => {
  it('is a review capability that never expires', () => {
    expect(isPublishAccessToken(pb1)).toBe(true);
    expect(isReviewAccessToken(pb1)).toBe(true);
    const access = parseReviewAccess(`https://app.example.org/review/box123/pub_abc#${pb1}`);
    expect(access).toEqual({ boxId: 'box123', reviewId: 'pub_abc', token: pb1 });
    expect(reviewAccessExpiresAt(access!)).toBe(Infinity);
  });

  it('only matches its own box and publish', () => {
    expect(parseReviewAccess(`https://app.example.org/review/other/pub_abc#${pb1}`)).toBeNull();
    expect(isPublishAccessToken('pb1.box123.pub_abc')).toBe(false);
  });
});

describe('publish routes', () => {
  it('opens the results page and one tester', () => {
    expect(parseRoute('/box/box123/publish', '', '')).toEqual({ name: 'box', boxId: 'box123', token: '', view: 'publish' });
    expect(parseRoute('/box/box123/publish/tst_1', '', '')).toEqual({ name: 'box', boxId: 'box123', token: '', view: 'publish', tester: 'tst_1' });
  });
});

describe('tester send failures', () => {
  it('says the places are taken or the test was closed', () => {
    expect(reportSendFailure({ status: 409, message: 'all tester places are taken' }, true).key).toBe('testerFull');
    expect(reportSendFailure({ status: 410, message: 'this test has closed' }, true).key).toBe('testerClosed');
    expect(reportSendFailure({ status: 409, message: 'the review changed; keep your draft and reopen the box' }, true).key).toBe('reportSendReviewChanged');
  });
});

describe('publish row', () => {
  const t = (key: string, values?: Record<string, unknown>) => `${key}:${values?.done}/${values?.total}`;
  const base: Publish = { id: 'pub_1', humans: 5, rewardKind: 'none', rewardAmount: 0, ais: 5, aiAuto: false, reportMode: 'pick', createdAt: '', humansDone: 3, aisDone: 1, aisTesting: 2 };
  it('counts people and AI, and says when the AI is still testing', () => {
    expect(publishSummary(t, base)).toBe('publishSummaryHumans:3/5 · publishSummaryAITesting:1/5');
    expect(publishSummary(t, { ...base, aisTesting: 0, aisDone: 5 })).toBe('publishSummaryHumans:3/5 · publishSummaryAI:5/5');
    expect(publishSummary(t, { ...base, ais: 0 })).toBe('publishSummaryHumans:3/5');
  });
});
