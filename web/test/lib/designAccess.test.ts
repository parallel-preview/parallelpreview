// The app recognizes the design page Universal Link and parallelsandbox://design/<id>, leaving other links to other handlers; "Open in app" in a mobile browser launches the app.
import { describe, expect, it } from 'vitest';
import { designIdFromAppLink, openInAppLink } from '../../src/lib/designAccess';

describe('design links the app opens', () => {
  it('reads the universal link and the app scheme', () => {
    expect(designIdFromAppLink('https://app.example.com/design/dsg_cc1b5d90a7b87b1ff7d2')).toBe('dsg_cc1b5d90a7b87b1ff7d2');
    expect(designIdFromAppLink(' https://app.example.com/design/dsg_abc/?lang=en ')).toBe('dsg_abc');
    expect(designIdFromAppLink('parallelsandbox://design/dsg_abc')).toBe('dsg_abc');
    expect(designIdFromAppLink('parallelsandbox://design/dsg_abc#x')).toBe('dsg_abc');
  });

  it('reads the universal link on both App domains', () => {
    expect(designIdFromAppLink('https://app.example.org/design/dsg_cc1b5d90a7b87b1ff7d2')).toBe('dsg_cc1b5d90a7b87b1ff7d2');
    expect(designIdFromAppLink(' https://App.Example.org/design/dsg_abc/?lang=en ')).toBe('dsg_abc');
  });

  it('does not read design links on other domains', () => {
    for (const host of ['example.org', 'evil.app.example.org', 'app.example.org.evil.example', 'app.dev.example.com', 'app.example.org:8443']) {
      expect(designIdFromAppLink(`https://${host}/design/dsg_abc`)).toBeNull();
    }
    expect(designIdFromAppLink('http://app.example.org/design/dsg_abc')).toBeNull();
  });

  it('leaves other links to the other handlers', () => {
    expect(designIdFromAppLink('https://app.example.com/review/b1/r1#rv1.x')).toBeNull();
    expect(designIdFromAppLink('https://evil.example/design/dsg_abc')).toBeNull();
    expect(designIdFromAppLink('https://app.example.com/design/dsg_abc/extra')).toBeNull();
    expect(designIdFromAppLink('parallelsandbox://box/b1?t=x')).toBeNull();
    expect(designIdFromAppLink('parallelsandbox://design/notadesign')).toBeNull();
  });
});

describe('open in app', () => {
  const here = 'https://app.example.com/design/dsg_abc?lang=ja';
  it('opens the app scheme on iPhone and iPad', () => {
    expect(openInAppLink('dsg_abc', here, { userAgent: 'Mozilla/5.0 (iPhone; CPU iPhone OS 18_6 like Mac OS X) AppleWebKit/605.1.15 Mobile/15E148 Safari/604.1' })).toBe('parallelsandbox://design/dsg_abc');
    // Safari on iPadOS claims to be Macintosh; touch points make it an iPad
    expect(openInAppLink('dsg_abc', here, { userAgent: 'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 Version/18.6 Safari/605.1.15', maxTouchPoints: 5 })).toBe('parallelsandbox://design/dsg_abc');
  });

  it('comes back to the page on Android when the app cannot open it', () => {
    const link = openInAppLink('dsg_abc', here, { userAgent: 'Mozilla/5.0 (Linux; Android 15; Pixel 9) AppleWebKit/537.36 Chrome/131.0 Mobile Safari/537.36' });
    expect(link).toBe(`intent://design/dsg_abc#Intent;scheme=parallelsandbox;package=com.parallelsandbox.app;S.browser_fallback_url=${encodeURIComponent(here)};end`);
  });

  it('has nothing to open on a computer', () => {
    expect(openInAppLink('dsg_abc', here, { userAgent: 'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 Chrome/131.0 Safari/537.36', maxTouchPoints: 0 })).toBeNull();
    expect(openInAppLink('dsg_abc', here, { userAgent: 'Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/131.0 Safari/537.36' })).toBeNull();
    expect(openInAppLink('not-a-design', here, { userAgent: 'Mozilla/5.0 (iPhone; CPU iPhone OS 18_6 like Mac OS X)' })).toBeNull();
  });
});
