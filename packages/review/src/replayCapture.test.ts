// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from 'vitest';
import { recordScrollAnchors, SCROLL_ANCHOR_TAG } from './replayCapture';

// jsdom has no layout: positions and elementsFromPoint are stubbed
const at = <T extends Element>(el: T, top: number, height = 40): T => {
  el.getBoundingClientRect = () => ({ left: 0, top, width: 400, height, right: 400, bottom: top + height, x: 0, y: top, toJSON: () => ({}) }) as DOMRect;
  return el;
};

afterEach(() => {
  vi.useRealTimers();
  document.body.innerHTML = '';
  delete (document as { elementsFromPoint?: unknown }).elementsFromPoint;
});

describe('recordScrollAnchors', () => {
  function setup() {
    vi.useFakeTimers();
    const chat = at(document.createElement('div'), 100, 500);
    const header = at(Object.assign(document.createElement('div'), { textContent: '標題列' }), 300);
    header.style.position = 'sticky';
    const line = at(Object.assign(document.createElement('p'), { textContent: '中間那一行' }), 330);
    chat.append(header, line);
    document.body.append(chat);
    // At the middle of the scroller (y 350), stacked top to bottom: the sticky header, the line, the scroller itself
    document.elementsFromPoint = () => [header, line, chat, document.body];
    const ids = new Map<Node, number>([[document, 1], [chat, 10], [header, 11], [line, 12]]);
    const record = { mirror: { getId: (node: Node | null | undefined) => (node && ids.get(node)) ?? -1 }, addCustomEvent: vi.fn() };
    return { chat, record };
  }

  it('records the element in the middle of what scrolled and how far it is from the top, once per burst of scrolling', async () => {
    const { chat, record } = setup();
    const anchors = recordScrollAnchors(record);
    chat.dispatchEvent(new Event('scroll'));
    chat.dispatchEvent(new Event('scroll'));
    await vi.advanceTimersByTimeAsync(100);
    chat.dispatchEvent(new Event('scroll'));
    expect(record.addCustomEvent).not.toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(100);
    // The sticky header does not scroll, so it cannot be the anchor: take the line beneath it
    expect(record.addCustomEvent).toHaveBeenCalledTimes(1);
    expect(record.addCustomEvent).toHaveBeenCalledWith(SCROLL_ANCHOR_TAG, { id: 10, anchor: 12, offset: 230 });
    // Scrolling again after a pause records again; nothing is recorded after stop
    chat.dispatchEvent(new Event('scroll'));
    await vi.advanceTimersByTimeAsync(200);
    expect(record.addCustomEvent).toHaveBeenCalledTimes(2);
    anchors.stop();
    chat.dispatchEvent(new Event('scroll'));
    await vi.advanceTimersByTimeAsync(200);
    expect(record.addCustomEvent).toHaveBeenCalledTimes(2);
  });

  it('when the middle falls between two messages, takes the nearest element above or below', async () => {
    const { chat, record } = setup();
    const line = chat.querySelector('p')!;
    // The middle (y 350) only hits the scroller itself; 24px up (y 326) hits the line
    document.elementsFromPoint = (_x: number, y: number) => (y < 340 ? [line, chat, document.body] : [chat, document.body]);
    const anchors = recordScrollAnchors(record);
    chat.dispatchEvent(new Event('scroll'));
    await vi.advanceTimersByTimeAsync(200);
    expect(record.addCustomEvent).toHaveBeenCalledWith(SCROLL_ANCHOR_TAG, { id: 10, anchor: 12, offset: 230 });
    anchors.stop();
  });

  it('a page that scrolls as a whole is anchored on the document', async () => {
    const { record } = setup();
    const anchors = recordScrollAnchors(record);
    document.dispatchEvent(new Event('scroll'));
    await vi.advanceTimersByTimeAsync(200);
    expect(record.addCustomEvent).toHaveBeenCalledWith(SCROLL_ANCHOR_TAG, { id: 1, anchor: 12, offset: 330 });
    anchors.stop();
  });

  it('what is already scrolled when a full snapshot is taken gets an anchor without waiting for the next scroll', async () => {
    const { chat, record } = setup();
    Object.defineProperty(chat, 'scrollTop', { configurable: true, value: 900 });
    const anchors = recordScrollAnchors(record);
    await vi.advanceTimersByTimeAsync(0);
    expect(record.addCustomEvent).toHaveBeenCalledTimes(1);
    expect(record.addCustomEvent).toHaveBeenCalledWith(SCROLL_ANCHOR_TAG, { id: 10, anchor: 12, offset: 230 });
    // The next full snapshot (navigation, checkout) records again
    anchors.snapshot();
    await vi.advanceTimersByTimeAsync(0);
    expect(record.addCustomEvent).toHaveBeenCalledTimes(2);
    anchors.stop();
  });
});
