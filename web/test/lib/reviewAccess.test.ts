import { afterEach, describe, expect, it, vi } from 'vitest';
import { activateReviewAccess, appReviewLink, isReviewAccessToken, onReviewAccessRefused, parseReviewAccess, reviewAccessExpiresAt, reviewAccessRefused, reviewBack, reviewNavigation, reviewTokenFor } from '../../src/lib/reviewAccess';

const token = 'rv1.box1.review1.1900000000.signed_value';
const url = `https://app.example.com/review/box1/review1#${token}`;
afterEach(() => { activateReviewAccess(null); vi.unstubAllGlobals(); });

describe('shared review entry', () => {
  it('opens the App only for review links on the App domain', () => {
    expect(appReviewLink(url)).toEqual({ boxId: 'box1', reviewId: 'review1', token });
    expect(appReviewLink(`  ${url}  `)?.boxId).toBe('box1');
    expect(appReviewLink(url.replace('app.example.com', 'evil.example'))).toBeNull();
    expect(appReviewLink(url.replace('https://', 'http://'))).toBeNull();
    expect(appReviewLink('https://app.example.com/billing')).toBeNull();
    expect(appReviewLink(url.replace(token, 'rv1.box2.review1.1900000000.signed_value'))).toBeNull();
  });

  it('opens the review link the shell link router hands over as parallelsandbox://review/…', () => {
    expect(appReviewLink(`parallelsandbox://review/box1/review1#${token}`)).toEqual({ boxId: 'box1', reviewId: 'review1', token });
    expect(appReviewLink(`parallelsandbox://review/box1/review1/use#${token}`)?.boxId).toBe('box1');
    expect(appReviewLink(`parallelsandbox://review/box2/review1#${token}`)).toBeNull();
    expect(appReviewLink(`parallelsandbox://review//evil.example/box1/review1#${token}`)).toBeNull();
    expect(appReviewLink('parallelsandbox://review/box1/review1')).toBeNull();
  });

  it('opens review links on both App domains and on no other domain', () => {
    const preview = url.replace('app.example.com', 'app.example.org');
    expect(appReviewLink(preview)).toEqual({ boxId: 'box1', reviewId: 'review1', token });
    expect(appReviewLink(preview.replace('app.example.org', 'APP.Example.org'))?.boxId).toBe('box1');
    expect(appReviewLink(preview.replace('https://', 'http://'))).toBeNull();
    expect(appReviewLink('https://app.example.org/billing')).toBeNull();
    for (const host of ['example.org', 'evil.app.example.org', 'app.example.org.evil.example', 'app.dev.example.com', 'app.example.org:8443']) {
      expect(appReviewLink(url.replace('app.example.com', host))).toBeNull();
    }
    expect(appReviewLink(`https://evil.example/review/box1/review1?next=https://app.example.org/review/#${token}`)).toBeNull();
  });

  it('opens only the box and review bound to the capability', () => {
    expect(parseReviewAccess(url)).toEqual({ boxId: 'box1', reviewId: 'review1', token });
    expect(parseReviewAccess(url.replace('/box1/', '/box2/'))).toBeNull();
    expect(parseReviewAccess(url.replace('/review1#', '/review2#'))).toBeNull();
    expect(parseReviewAccess(url.replace('#', '?access='))).toBeNull();
    expect(parseReviewAccess(url.replace(token, 'v1.box1.1900000000.nonce.signature'))).toBeNull();
    expect(parseReviewAccess(`${url}%`)).toBeNull();
  });

  it('preserves the share capability across details, use and reload', () => {
    activateReviewAccess(parseReviewAccess(url));
    const details = reviewNavigation('/box/box1');
    expect(details).toBe(`/review/box1/review1/details#${token}`);
    expect(parseReviewAccess(details)?.token).toBe(token);
    expect(reviewNavigation('/box/box1/use')).toBe(`/review/box1/review1/use#${token}`);
    expect(reviewNavigation('/')).toBe(`/review/box1/review1#${token}`);
  });

  it('has no product-page review bar route any more', () => {
    expect(parseReviewAccess(`https://app.example.com/review/box1/review1/bar#${token}`)).toBeNull();
  });

  it('never carries review access to another box or an account page', () => {
    activateReviewAccess(parseReviewAccess(url));
    expect(reviewTokenFor('box2')).toBe('');
    expect(reviewNavigation('/box/box2/use')).toBe(`/review/box1/review1#${token}`);
    expect(reviewNavigation('/billing')).toBe(`/review/box1/review1#${token}`);
  });

  it('keeps normal member navigation and token types separate', () => {
    expect(reviewNavigation('/box/box2')).toBe('/box/box2');
    expect(isReviewAccessToken('member.jwt.token')).toBe(false);
    expect(isReviewAccessToken('vw1.box1.1900000000.signature')).toBe(false);
  });
});

describe('back from the box page of a review link', () => {
  it('goes to this device\'s own box list only when signed in, with a full page load out of the link', () => {
    const stored: Record<string, string> = {};
    const assign = vi.fn();
    vi.stubGlobal('localStorage', { getItem: (key: string) => stored[key] ?? null });
    vi.stubGlobal('window', { location: { assign } });
    expect(reviewBack()).toBeUndefined();
    stored.accessToken = 'member-token';
    reviewBack()!();
    expect(assign).toHaveBeenCalledWith('/');
  });
});

// control refuses this page's link (handover withdrawn, box closed, past its expiry): the handover page switches to "link has ended"
describe('review access refused', () => {
  it('tells the page only about the link it opened', () => {
    activateReviewAccess(parseReviewAccess(url));
    const listener = vi.fn();
    const stop = onReviewAccessRefused(listener);
    reviewAccessRefused('rv1.box2.review9.1900000000.signed_value');
    reviewAccessRefused('v1.box1.1900000000.nonce.signature');
    expect(listener).not.toHaveBeenCalled();
    reviewAccessRefused(token);
    expect(listener).toHaveBeenCalledOnce();
    stop();
    reviewAccessRefused(token);
    expect(listener).toHaveBeenCalledOnce();
  });

  it('says nothing on a page without a review link', () => {
    activateReviewAccess(null);
    const listener = vi.fn();
    const stop = onReviewAccessRefused(listener);
    reviewAccessRefused(token);
    expect(listener).not.toHaveBeenCalled();
    stop();
  });

  it('reads the expiry the link was signed with', () => {
    expect(reviewAccessExpiresAt(parseReviewAccess(url)!)).toBe(1_900_000_000_000);
  });
});
