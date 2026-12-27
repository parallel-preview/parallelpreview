import { describe, expect, it } from 'vitest';
import {
  androidOpenUrl, cleanClientName, connectedDevice, connectedPagePath, handoffCodeFromPath, handoffPageUrl, playStoreUrl,
} from '../../src/lib/connectedLinks';

const CODE = 'AbCdEfGhIjKlMnOpQrStUvWxYz012-_9';

describe('links on the Connected page', () => {
  it('tells apart the app, Android, iPhone (including an iPad that claims to be Macintosh) and desktop', () => {
    expect(connectedDevice({ userAgent: 'Mozilla/5.0 (Linux; Android 15; Pixel 9)' }, true)).toBe('app');
    expect(connectedDevice({ userAgent: 'Mozilla/5.0 (Linux; Android 15; Pixel 9)' }, false)).toBe('android');
    expect(connectedDevice({ userAgent: 'Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X)' }, false)).toBe('iphone');
    expect(connectedDevice({ userAgent: 'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7)', maxTouchPoints: 5 }, false)).toBe('iphone');
    expect(connectedDevice({ userAgent: 'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7)', maxTouchPoints: 0 }, false)).toBe('computer');
  });

  it('the Android QR is /m/<code> on the app domain, and the Google Play referrer carries login=<code>', () => {
    expect(handoffPageUrl('https://app.example.org', CODE)).toBe(`https://app.example.org/m/${CODE}`);
    const play = new URL(playStoreUrl(CODE));
    expect(play.origin + play.pathname).toBe('https://play.google.com/store/apps/details');
    expect(play.searchParams.get('id')).toBe('com.parallelsandbox.app');
    expect(play.searchParams.get('referrer')).toBe(`login=${CODE}`);
    expect(new URL(playStoreUrl()).searchParams.has('referrer')).toBe(false);
  });

  it('Android browser: an intent opens /m/<code> in the app, falling back to Google Play when it is not installed', () => {
    const url = androidOpenUrl('app.example.org', CODE);
    expect(url.startsWith(`intent://app.example.org/m/${CODE}#Intent;scheme=https;package=com.parallelsandbox.app;`)).toBe(true);
    const fallback = decodeURIComponent(url.match(/S\.browser_fallback_url=([^;]+);end$/)![1]);
    expect(fallback).toBe(playStoreUrl(CODE));
  });

  it('/m/ paths only accept well-formed codes', () => {
    expect(handoffCodeFromPath(`/m/${CODE}`)).toBe(CODE);
    expect(handoffCodeFromPath(`/m/${CODE}/`)).toBe(CODE);
    expect(handoffCodeFromPath('/m/short')).toBeNull();
    expect(handoffCodeFromPath(`/design/${CODE}`)).toBeNull();
  });

  it('puts the AI tool name in ?client=, without control characters and truncated when too long', () => {
    expect(connectedPagePath('Claude Code')).toBe('/connected?client=Claude%20Code');
    expect(connectedPagePath('')).toBe('/connected');
    expect(cleanClientName('Cursor\u0007\n')).toBe('Cursor');
    expect(cleanClientName('x'.repeat(80))).toHaveLength(60);
  });
});
