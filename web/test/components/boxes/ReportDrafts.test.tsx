// @vitest-environment jsdom
// The report's "one more overall note": saved when typing pauses, without clicking elsewhere first; sending or discarding cancels the pending save,
// so text already sent is not written back into a new draft.
import { act, createElement } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { ReportNote } from '../../../src/shell';
import { attachmentSource } from '../../../src/host/review';

// The SDK (host) initializes the platform's i18n on load and needs react-i18next's other exports: replace only useTranslation
vi.mock('../../../src/i18n/react', async (importOriginal) => ({ ...(await importOriginal<object>()), useTranslation: () => ({ t: (key: string) => key }) }));
vi.mock('../../../src/components/boxes/MediaDownloadButton', () => ({ MediaDownloadButton: () => null }));
vi.mock('../../../src/components/boxes/RecordingVideo', () => ({ RecordingVideo: () => null }));
vi.mock('../../../src/components/boxes/ReportDelivery', () => ({ ReportDelivery: () => null }));
vi.mock('../../../src/components/boxes/ImageLightbox', () => ({ ImageLightbox: ({ url }: { url: string }) => createElement('div', { 'data-testid': 'image-lightbox', 'data-url': url }) }));
vi.mock('../../../src/shell', async (original) => ({ ...(await original<typeof import('../../../src/shell')>()), recordingTime: () => '0:00' }));

let root: Root;
let container: HTMLDivElement;

beforeEach(() => {
  vi.useFakeTimers();
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  vi.stubGlobal('matchMedia', () => ({ matches: false, addEventListener() {}, removeEventListener() {} }));
  vi.stubGlobal('ResizeObserver', class { observe() {} disconnect() {} });
  URL.createObjectURL = () => 'blob:shot';
  URL.revokeObjectURL = () => {};
  container = document.createElement('div');
  document.body.append(container);
  root = createRoot(container);
});
afterEach(async () => {
  await act(async () => root.unmount());
  container.remove();
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

async function renderSection(notes: ReportNote[] = [], extra: { onAttachImages?: (files: File[]) => void; dictation?: { token: string } } = {}) {
  const { ReportDraftSection } = await import('../../../src/components/boxes/ReportDrafts');
  const props = {
    draft: { id: 'd1', text: '', notes, recordings: [] },
    text: '', onTextChange: vi.fn(), onTextBlur: vi.fn(), onTextSave: vi.fn(),
    busy: false, hasReports: true, sendState: 'idle' as const, sendError: '', draftError: '',
    onDeleteNote: vi.fn(), onEditNote: vi.fn(), onDeleteRecording: vi.fn(), onDiscard: vi.fn(), skipDraftSave: { current: false }, onSend: vi.fn(),
    ...extra,
  };
  await act(async () => root.render(createElement(ReportDraftSection, props)));
  return props;
}
const textarea = () => container.querySelector<HTMLTextAreaElement>('textarea[aria-label="reviewOverall"]')!;
const noteText = () => container.querySelector<HTMLTextAreaElement>('[data-testid="report-note-text"]')!;
const type = (value: string, field = textarea()) => act(() => {
  Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value')!.set!.call(field, value);
  field.dispatchEvent(new Event('input', { bubbles: true }));
});
const wait = (ms: number) => act(() => { vi.advanceTimersByTime(ms); });

describe('report overall text', () => {
  it('saves the newest text once typing pauses, without leaving the field first', async () => {
    const props = await renderSection();
    await type('a'); await type('ab'); await type('abc');
    expect(props.onTextChange).toHaveBeenLastCalledWith('abc');
    await wait(499);
    expect(props.onTextSave).not.toHaveBeenCalled();
    await wait(1);
    expect(props.onTextSave).toHaveBeenCalledOnce();
    expect(props.onTextSave).toHaveBeenCalledWith('abc');
  });

  it.each(['review-send', 'review-discard'])('drops the pending save when %s is pressed', async (testId) => {
    const props = await renderSection();
    await type('already sent');
    await act(() => { container.querySelector<HTMLButtonElement>(`[data-testid="${testId}"]`)!.click(); });
    await wait(1000);
    expect(props.onTextSave).not.toHaveBeenCalled();
    expect(testId === 'review-send' ? props.onSend : props.onDiscard).toHaveBeenCalledOnce();
  });

  it('leaving the field saves through the blur path, not a second timed save', async () => {
    const props = await renderSection();
    await type('abc');
    await act(() => { textarea().dispatchEvent(new FocusEvent('focusout', { bubbles: true })); });
    expect(props.onTextBlur).toHaveBeenCalledOnce();
    await wait(1000);
    expect(props.onTextSave).not.toHaveBeenCalled();
  });
});

// Circled images on the report list: tap a thumbnail to see the whole image; the text stays editable until sent, is always saved before sending, so sending carries the edited text.
describe('report notes', () => {
  const note: ReportNote = { id: 'n1', text: '數字沒有對齊', image: new Blob(['x'], { type: 'image/jpeg' }), source: { kind: 'session', label: '你進去用的過程', seconds: 39, recordingId: 'rec1' } };

  it('tapping the thumbnail opens the whole screenshot', async () => {
    await renderSection([note]);
    expect(container.querySelector('[data-testid="image-lightbox"]')).toBeNull();
    await act(() => { container.querySelector<HTMLButtonElement>('[data-testid="report-note-image"]')!.click(); });
    expect(container.querySelector('[data-testid="image-lightbox"]')?.getAttribute('data-url')).toBe('blob:shot');
  });

  it('the note text is editable and saved once typing pauses', async () => {
    const props = await renderSection([note]);
    expect(noteText().value).toBe('數字沒有對齊');
    await type('數字要靠右', noteText());
    await wait(499);
    expect(props.onEditNote).not.toHaveBeenCalled();
    await wait(1);
    expect(props.onEditNote).toHaveBeenCalledOnce(); expect(props.onEditNote).toHaveBeenCalledWith('n1', '數字要靠右');
  });

  it('pressing send saves a pending note edit first, without saving it twice', async () => {
    const props = await renderSection([note]);
    await type('數字要靠右', noteText());
    await act(() => { container.querySelector<HTMLButtonElement>('[data-testid="review-send"]')!.click(); });
    expect(props.onEditNote).toHaveBeenCalledOnce(); expect(props.onEditNote).toHaveBeenCalledWith('n1', '數字要靠右');
    expect(props.onEditNote.mock.invocationCallOrder[0]).toBeLessThan(props.onSend.mock.invocationCallOrder[0]);
    await wait(1000);
    expect(props.onEditNote).toHaveBeenCalledOnce();
  });

  it('leaving the note saves right away', async () => {
    const props = await renderSection([note]);
    await type('改好了', noteText());
    await act(() => { noteText().dispatchEvent(new FocusEvent('focusout', { bubbles: true })); });
    expect(props.onEditNote).toHaveBeenCalledOnce(); expect(props.onEditNote).toHaveBeenCalledWith('n1', '改好了');
  });
});

// The report box can attach images: pick from photos or files, or paste a screenshot; only images are taken, and pasted text goes into the box as usual.
describe('attaching images', () => {
  const shot = new File(['x'], 'shot.png', { type: 'image/png' });
  const doc = new File(['x'], 'notes.pdf', { type: 'application/pdf' });

  it('picking files hands over only the images', async () => {
    const onAttachImages = vi.fn();
    await renderSection([], { onAttachImages });
    const input = container.querySelector<HTMLInputElement>('[data-testid="report-attach-input"]')!;
    expect(input.accept).toBe('image/*');
    Object.defineProperty(input, 'files', { value: [shot, doc], configurable: true });
    await act(() => { input.dispatchEvent(new Event('change', { bubbles: true })); });
    expect(onAttachImages).toHaveBeenCalledWith([shot]);
  });

  it('pasting a screenshot attaches it instead of typing; pasting text does not', async () => {
    const onAttachImages = vi.fn();
    await renderSection([], { onAttachImages });
    const paste = (files: File[]) => {
      const event = new Event('paste', { bubbles: true, cancelable: true });
      Object.defineProperty(event, 'clipboardData', { value: { files } });
      act(() => { textarea().dispatchEvent(event); });
      return event;
    };
    expect(paste([shot]).defaultPrevented).toBe(true);
    expect(onAttachImages).toHaveBeenCalledWith([shot]);
    expect(paste([]).defaultPrevented).toBe(false);
    expect(onAttachImages).toHaveBeenCalledOnce();
  });

  it('an attached image asks what the AI should notice, a circled screenshot what to change', async () => {
    await renderSection([{ id: 'a1', text: '', image: shot, source: attachmentSource('你附的圖') }]);
    expect(noteText().placeholder).toBe('reportExplainAttachment');
    await renderSection([{ id: 'n1', text: '', image: shot, source: { kind: 'session', label: '你進去用的過程' } }]);
    expect(noteText().placeholder).toBe('reportExplain');
  });

  it('has no attach button when the page does not take images', async () => {
    await renderSection();
    expect(container.querySelector('[data-testid="report-attach-image"]')).toBeNull();
  });
});

describe('voice input', () => {
  it('shows the mic only when the page gives a dictation token', async () => {
    await renderSection();
    expect(container.querySelector('[data-testid="report-voice"]')).toBeNull();
    await renderSection([], { dictation: { token: 'member-token' } });
    expect(container.querySelector('[data-testid="report-voice"]')).not.toBeNull();
  });

  // On touch devices the host extends the tap area of data-slot="button" to 44px with ::after: if the button is not relative, that hot zone covers
  // the whole block around it and a swipe starts recording
  it('every button the host widens on touch keeps its hit area on itself', async () => {
    await renderSection([], { dictation: { token: 'member-token' }, onAttachImages: vi.fn() });
    const widened = [...container.querySelectorAll<HTMLElement>('[data-slot="button"]')];
    expect(widened.map((el) => el.dataset.testid)).toEqual(expect.arrayContaining(['report-attach-image', 'report-voice']));
    for (const el of widened) expect(el.classList.contains('relative') || el.classList.contains('absolute') || el.classList.contains('fixed')).toBe(true);
  });

  it('the first tap explains where the voice goes before listening', async () => {
    localStorage.clear();
    await renderSection([], { dictation: { token: 'member-token' } });
    await act(() => { container.querySelector<HTMLButtonElement>('[data-testid="report-voice"]')!.click(); });
    expect(document.querySelector('[data-testid="voice-consent-dialog"]')).not.toBeNull();
    expect(container.querySelector('[data-testid="report-voice"]')).not.toBeNull();
  });
});

describe('send result', () => {
  it('closes back to the box or the design, the same for the account and for someone with the shared link', async () => {
    const { ReportSendDialog } = await import('../../../src/components/boxes/ReportDrafts');
    for (const [kind, label] of [['box', 'reportBackToBox'], ['design', 'reportBackToDesign']] as const) {
      await act(async () => root.render(createElement(ReportSendDialog, { open: true, sendState: 'sent', sendError: '', receipt: null, target: { kind, id: 'x1' }, onClose: () => {}, onRetry: () => {} })));
      const buttons = [...document.body.querySelectorAll('[data-testid="report-send-result"] button')].map((button) => button.textContent);
      expect(buttons).toContain(label);
    }
  });
});
