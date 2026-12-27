import { describe, expect, it } from 'vitest';
import { boxDetailOf } from '../../src/lib/boxDetail';
import { parseRoute } from '../../src/lib/router';

const at = (path: string, search = '') => boxDetailOf(parseRoute(path, search, ''));

describe('boxDetailOf', () => {
  it('keeps the detail pane closed outside a box', () => {
    expect(at('/')).toBeNull();
    expect(at('/account')).toBeNull();
  });

  it('swipes back to the list from pages whose back button goes to the list', () => {
    expect(at('/box/abc')).toEqual({ swipeBack: true, slide: true });
    expect(at('/box/abc/screen')).toEqual({ swipeBack: true, slide: true });
    expect(at('/box/abc', '?unit=draft&topic=login')).toEqual({ swipeBack: true, slide: true });
  });

  it('does not swipe back to the list from layers whose back returns to the box page', () => {
    expect(at('/box/abc', '?t=takeover-token')).toEqual({ swipeBack: false, slide: true });
    expect(at('/box/abc/media')).toEqual({ swipeBack: false, slide: true });
  });

  it('opens a design page in the same detail pane, swiping back to the list', () => {
    expect(at('/design/dsg_9e59fbef62aac1aa')).toEqual({ swipeBack: true, slide: true });
    expect(at('/design/not-a-design')).toBeNull();
  });

  it('opens use without sliding so the product page lands where the stage is', () => {
    expect(at('/box/abc/use')).toEqual({ swipeBack: false, slide: false });
  });
});
