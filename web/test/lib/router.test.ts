// @vitest-environment jsdom
import { act, createElement } from 'react';
import { createRoot } from 'react-dom/client';
import { describe, expect, it, vi } from 'vitest';
import { OverlayScope, boxPath, boxUsePath, closeLayer, closeOverlay, designPath, navigate, openOverlay, parseRoute, useOverlaySession, useRoute } from '../../src/lib/router';

// A design has its own page: /design/<dsg_…>, not under a box
describe('design route', () => {
  it('opens /design/<designId> as the design page', () => {
    expect(parseRoute('/design/dsg_9e59fbef62aac1aa', '', '')).toEqual({ name: 'design', designId: 'dsg_9e59fbef62aac1aa' });
    expect(parseRoute('/design/dsg_abc/', '', '')).toEqual({ name: 'design', designId: 'dsg_abc' });
    expect(parseRoute(designPath('dsg_abc'), '', '')).toEqual({ name: 'design', designId: 'dsg_abc' });
  });

  it('takes only design ids, not a version id or a box id', () => {
    expect(parseRoute('/design/dsn_9e59fbef62aac1aa0fd5', '', '').name).toBe('not-found');
    expect(parseRoute('/design/uf8lrpr7fjcj', '', '').name).toBe('not-found');
    expect(parseRoute('/design/dsg_abc/extra', '', '').name).toBe('not-found');
  });
});

// Tapping a review card in a conversation opens the box page over that conversation: navigating within this layer leaves the URL alone, and going home closes it
describe('overlay', () => {
  it('opens, moves between box pages and closes without touching the address', () => {
    vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
    const before = window.location.href;
    const seen: Array<string | null> = [];
    let route = '';
    const Probe = () => { seen.push(useOverlaySession()); return null; };
    const Page = () => { route = JSON.stringify(useRoute()); return null; };
    const root = createRoot(document.body.appendChild(document.createElement('div')));
    act(() => root.render(createElement('div', null, createElement(Probe), createElement(OverlayScope.Provider, { value: true }, createElement(Page)))));
    act(() => openOverlay(boxUsePath('box1'), 's1'));
    expect(seen[seen.length - 1]).toBe('s1');
    expect(JSON.parse(route)).toMatchObject({ name: 'box', boxId: 'box1', view: 'use' });
    act(() => navigate(boxPath('box1', '')));
    expect(JSON.parse(route)).toMatchObject({ name: 'box', boxId: 'box1' });
    expect(closeLayer()).toBe(false);
    expect(window.location.href).toBe(before);
    act(() => navigate('/'));
    expect(seen[seen.length - 1]).toBeNull();
    act(() => openOverlay(boxPath('box1', ''), 's1'));
    act(() => closeOverlay());
    expect(seen[seen.length - 1]).toBeNull();
    expect(window.location.href).toBe(before);
    act(() => root.unmount());
  });
});
