import { describe, expect, it } from 'vitest';
import type { BoxSummary } from '../../src/api/types';
import { reviewTarget } from '../../src/lib/reviewTarget';

const box = (review: BoxSummary['review']) => ({ id: 'box-1', review, services: [{ name: 'web', port: 3000, web: true, url: 'https://example.com' }] }) as BoxSummary;

describe('reviewTarget', () => {
  it('waits for the AI to hand over before offering a product review', () => {
    expect(reviewTarget(box(undefined))).toBeNull();
  });
  it('opens a screen review only while its device or desktop is still available', () => {
    const review = { id: 'review-1', screen: true, url: 'https://example.com', what: '', createdAt: '' };
    expect(reviewTarget({ ...box(review), screenInUse: true })).toEqual({ kind: 'screen' });
    expect(reviewTarget({ ...box(review), screenInUse: false })).toBeNull();
  });
  it('keeps a screen review usable while its box sleeps with the phone frozen alongside (opening it wakes both)', () => {
    const review = { id: 'review-1', screen: true, url: 'https://example.com', what: '', createdAt: '' };
    expect(reviewTarget({ ...box(review), status: 'frozen', screenInUse: true })).toEqual({ kind: 'screen' });
    expect(reviewTarget({ ...box(review), status: 'frozen', posterUrl: 'https://example.com/poster.png' })).toEqual({ kind: 'screen' });
    expect(reviewTarget({ ...box(review), status: 'frozen', screenInUse: false })).toBeNull();
  });
  it('opens a web review on the user device', () => {
    expect(reviewTarget(box({ id: 'review-1', screen: false, url: 'https://example.com', what: '', createdAt: '' }))).toEqual({ kind: 'web', url: 'https://example.com/' });
  });
});
