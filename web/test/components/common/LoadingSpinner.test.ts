// The loader's gap relies only on border-r-transparent: written together with border-current, a plugin loaded later that also uses border-current
// covers the gap, and the spinner looks like a still circle even while spinning.
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { describe, expect, it } from 'vitest';
import { LoadingSpinner } from '../../../src/components/common/LoadingSpinner';

const render = (props: Record<string, unknown> = {}) => renderToStaticMarkup(createElement(LoadingSpinner, props));

describe('LoadingSpinner', () => {
  it('does not use border-current, so a same-named rule from another plugin cannot cover the gap', () => {
    expect(render()).toContain('border-r-transparent');
    expect(render()).not.toContain('border-current');
  });

  it('screen readers skip it when the outer element provides the status text', () => {
    expect(render()).toContain('aria-hidden="true"');
  });

  it('the one on the tab reports its own status: it is read aloud, and its size comes after the shared classes', () => {
    const html = render({ role: 'status', 'aria-label': 'AI 處理中', className: 'size-3.5', 'data-testid': 'round-loader' });
    expect(html).toContain('role="status"');
    expect(html).toContain('aria-label="AI 處理中"');
    expect(html).toContain('data-testid="round-loader"');
    expect(html).not.toContain('aria-hidden');
    expect(html).toContain('animate-spin');
    expect(html).toContain('size-3.5');
  });
});
