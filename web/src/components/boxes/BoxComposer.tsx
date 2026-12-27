import { useEffect, useLayoutEffect, useRef, useState } from 'react';
import { useTranslation } from '../../i18n/react';
import { api, ApiError } from '../../api/client';
import { hasTouch } from '../../lib/platform';
import { MAX_IMAGES, imageFiles, prepareImage, type PendingImage } from '../../lib/images';
import { speechAvailable, useVoiceDictation } from '../../lib/voice/useVoiceDictation';
import type { PolishContext } from '../../lib/voice/polish';
import { grantVoiceConsent, hasVoiceConsent, voice as sharedVoice, iconRegistry } from '../../shell';
import { LoadingSpinner } from '../common/LoadingSpinner';
import { VoiceConsentDialog } from './VoiceConsentDialog';

const CloseIcon = iconRegistry.close;
// Older app shells may lack these icon names: draw nothing
const PhotoIcon: (typeof iconRegistry)['photo'] = iconRegistry.photo ?? (() => null);
const MicIcon: (typeof iconRegistry)['audio-on'] = iconRegistry['audio-on'] ?? (() => null);
const SendIcon: (typeof iconRegistry)['send-round'] = iconRegistry['send-round'] ?? (() => null);

// BoxComposer: the input box at the bottom of the box page for leaving the agent a message (modelled on a host app's chat input):
// pending images on top, text in the middle, and a row of image, voice and send at the bottom. While recording, the whole block
// becomes the recording bar.
// Images can be picked, pasted or dropped in; the agent receives them with the text on its next tool call.
// After voice stops, AI polishes it first (with the box name, goal and recent steps as context) before inserting or sending;
// after inserting, "switch back to original" stays above the input box.

const MAX_TEXTAREA_PX = 132;

interface Props {
  boxId: string;
  sessionToken: string;
  onSent: () => void;
  // Context for AI voice polish: box name, goal, recent steps and text on the takeover screen (read when recording stops; may be async)
  polishContext?: () => PolishContext | Promise<PolishContext>;
  // Called when the mic is pressed: recognise the current takeover frame first
  polishStart?: () => void;
}

export function BoxComposer({ boxId, sessionToken, onSent, polishContext, polishStart }: Props) {
  const { t } = useTranslation();
  const [draft, setDraftState] = useState('');
  const [images, setImagesState] = useState<PendingImage[]>([]);
  const [sending, setSending] = useState(false);
  const [error, setError] = useState('');
  const draftRef = useRef('');
  const imagesRef = useRef<PendingImage[]>([]);
  // Number of image batches still compressing: the send button, Enter and voice all go through send(), which won't send until
  // they're ready, so text never goes out while images silently lag behind
  const preparingRef = useRef(0);
  const [preparing, setPreparingState] = useState(0);
  const textareaRef = useRef<HTMLTextAreaElement>(null);
  const fileRef = useRef<HTMLInputElement>(null);

  const setDraft = (value: string) => {
    draftRef.current = value;
    setDraftState(value);
  };
  const setImages = (next: PendingImage[]) => {
    imagesRef.current = next;
    setImagesState(next);
  };
  const changePreparing = (delta: number) => {
    preparingRef.current += delta;
    setPreparingState(preparingRef.current);
  };

  const send = async () => {
    const text = draftRef.current.trim();
    const pending = imagesRef.current;
    if ((!text && pending.length === 0) || sending || preparingRef.current > 0) return;
    setSending(true);
    setError('');
    try {
      await api.sendBoxMessage(sessionToken, boxId, text, pending.map((image) => image.blob));
      pending.forEach((image) => URL.revokeObjectURL(image.url));
      setDraft('');
      setImages([]);
      voice.dismissPolish();
      onSent();
    } catch (err) {
      // The box is gone: retrying won't deliver either, so say so rather than asking to retry
      setError(t(err instanceof ApiError && err.status === 404 ? 'takeoverStatusGone' : 'composerSendFailed'));
    } finally {
      setSending(false);
    }
  };

  const voice = useVoiceDictation({
    sessionToken,
    getInput: () => draftRef.current,
    setInput: setDraft,
    onSend: () => void send(),
    polish: { context: () => polishContext?.() ?? {}, onStart: polishStart },
    onDeferToJarvisVoice: () => textareaRef.current?.focus(),
  });
  // "Switch back to original" is only offered while the polished text can still be found (hidden once the person edits it)
  const polishedShown = !!voice.polished && !voice.isVoiceMode && sharedVoice.revertPolish(draft, voice.polished) !== null;
  // Before first using voice, explain that audio is sent to OpenAI (Apple 5.1.2(i)); once agreed, this device isn't asked again
  const [voiceConsentOpen, setVoiceConsentOpen] = useState(false);
  const startVoice = () => {
    if (hasVoiceConsent()) void voice.startRecording();
    else setVoiceConsentOpen(true);
  };

  useEffect(() => () => imagesRef.current.forEach((image) => URL.revokeObjectURL(image.url)), []);

  useLayoutEffect(() => {
    const el = textareaRef.current;
    if (!el) return;
    el.style.height = 'auto';
    el.style.height = `${Math.min(el.scrollHeight, MAX_TEXTAREA_PX)}px`;
  }, [draft, voice.isVoiceMode]);

  const addImages = async (files: File[]) => {
    const room = MAX_IMAGES - imagesRef.current.length;
    if (room <= 0 || files.length === 0) return;
    if (files.length > room) setError(t('composerTooManyImages', { max: MAX_IMAGES }));
    else setError('');
    changePreparing(1);
    try {
      const prepared: PendingImage[] = [];
      for (const file of files.slice(0, room)) {
        try {
          prepared.push(await prepareImage(file));
        } catch {
          setError(t('composerImageFailed'));
        }
      }
      setImages([...imagesRef.current, ...prepared]);
    } finally {
      changePreparing(-1);
    }
  };

  const removeImage = (id: string) => {
    const target = imagesRef.current.find((image) => image.id === id);
    if (target) URL.revokeObjectURL(target.url);
    setImages(imagesRef.current.filter((image) => image.id !== id));
    // Removing an image means the limit can't be exceeded: clear only the "at most 4 images" message; keep send failures and
    // unreadable-image messages
    setError((current) => (current === t('composerTooManyImages', { max: MAX_IMAGES }) ? '' : current));
  };

  const canSend = (draft.trim().length > 0 || images.length > 0) && !sending && preparing === 0;
  // Preparing images or sending: the send button spins so people can see it's waiting, not unresponsive
  const busy = preparing > 0 || sending;
  const notice = voice.notice ? t(voice.notice) : error;

  return (
    <div
      className="shrink-0 bg-card px-4 pt-2"
      // With the keyboard open, pad above it (--mobile-panel-bottom is set by the shell before the keyboard animates), rising at the same speed as the keyboard
      style={{ paddingBottom: 'max(8px, var(--app-inset-bottom), var(--mobile-panel-bottom, 0px))', transition: 'padding-bottom 0.2s ease' }}
      data-testid="box-composer"
      onDragOver={(e) => {
        if (e.dataTransfer.types.includes('Files')) e.preventDefault();
      }}
      onDrop={(e) => {
        const files = imageFiles(e.dataTransfer.files);
        if (files.length === 0) return;
        e.preventDefault();
        void addImages(files);
      }}
    >
      <div className="mx-auto w-full max-w-[880px]">
        {notice && <div className="pb-1 text-[12px] text-destructive" data-testid="composer-notice">{notice}</div>}
        {polishedShown && (
          <div className="flex items-center gap-2 pb-1 text-[12px] text-muted-foreground" data-testid="composer-polished">
            <span className="min-w-0 truncate">{t(voice.polished?.text ? 'voicePolished' : 'voicePolishedEmpty')}</span>
            <button
              type="button"
              className="shrink-0 rounded px-1 font-medium text-primary [@media(hover:hover)]:hover:underline"
              onClick={voice.revertPolish}
              data-testid="composer-polish-revert"
            >
              {t('voiceRevertToRaw')}
            </button>
          </div>
        )}
        {voice.isVoiceMode ? (
          <sharedVoice.DictationBar
            isPreparing={voice.isPreparing}
            isTranscribing={voice.isTranscribing}
            isPolishing={voice.isPolishing}
            isRecognizing={voice.activity === 'recognizing'}
            audioLevels={voice.audioLevels}
            transcript={voice.transcript}
            onCancel={voice.stopForInsert}
            onSend={voice.stopForSend}
            surface="field"
          />
        ) : (
          <div className="flex flex-col gap-1 rounded-[18px] bg-muted px-3 pb-1 pt-2" data-testid="composer-field">
            {images.length > 0 && (
              <div className="flex gap-2 overflow-x-auto pb-1 pr-3 pt-3" data-testid="composer-images">
                {images.map((image) => (
                  <div key={image.id} className="relative size-14 shrink-0">
                    <div className="size-full overflow-hidden rounded-[10px] bg-background">
                      <img src={image.url} alt="" className="size-full object-cover" />
                    </div>
                    <button
                      type="button"
                      className="absolute left-[21px] top-[-9px] flex size-11 items-center justify-center"
                      aria-label={t('composerRemoveImage')}
                      onClick={() => removeImage(image.id)}
                    >
                      <span className="flex size-5 items-center justify-center rounded-full border border-white/80 bg-black/60 text-white">
                        <CloseIcon className="size-3" />
                      </span>
                    </button>
                  </div>
                ))}
              </div>
            )}
            <textarea
              ref={textareaRef}
              rows={1}
              value={draft}
              placeholder={t('composerPlaceholder')}
              className="w-full resize-none bg-transparent py-1 text-[14px] leading-[22px] outline-none placeholder:text-muted-foreground"
              onChange={(e) => setDraft(e.target.value)}
              onKeyDown={(e) => {
                if (e.key !== 'Enter' || e.shiftKey || e.nativeEvent.isComposing || hasTouch) return;
                e.preventDefault();
                void send();
              }}
              onPaste={(e) => {
                const files = imageFiles(e.clipboardData.files);
                if (files.length === 0) return;
                if (!e.clipboardData.getData('text')) e.preventDefault();
                void addImages(files);
              }}
              data-testid="composer-input"
            />
            <div className="-mx-2 flex h-11 items-center justify-between sm:h-10">
              <button
                type="button"
                className="flex size-11 items-center justify-center rounded-full sm:size-10 text-foreground disabled:opacity-40 [@media(hover:hover)]:hover:bg-foreground/5"
                aria-label={t('composerAttachImage')}
                title={t('composerAttachImage')}
                disabled={images.length >= MAX_IMAGES}
                onClick={() => fileRef.current?.click()}
                data-testid="composer-attach"
              >
                <PhotoIcon className="size-5" />
              </button>
              <input
                ref={fileRef}
                type="file"
                accept="image/*"
                multiple
                hidden
                onChange={(e) => {
                  const files = imageFiles(e.target.files ?? []);
                  e.target.value = '';
                  void addImages(files);
                }}
              />
              <div className="flex items-center">
                {speechAvailable() && <button
                  type="button"
                  className="flex size-11 items-center justify-center rounded-full sm:size-10 text-foreground [@media(hover:hover)]:hover:bg-foreground/5"
                  aria-label={t('composerVoice')}
                  title={t('composerVoice')}
                  onClick={startVoice}
                  data-testid="composer-voice"
                >
                  <MicIcon className="size-[22px]" />
                </button>}
                <button
                  type="button"
                  className="flex size-11 items-center justify-center text-primary sm:size-10 disabled:text-muted-foreground/40"
                  aria-label={t('timelineSend')}
                  title={t('timelineSend')}
                  disabled={!canSend}
                  aria-busy={busy}
                  onClick={() => void send()}
                  data-testid="composer-send"
                >
                  {busy ? <LoadingSpinner className="size-5 text-primary" /> : <SendIcon className="size-[26px]" />}
                </button>
              </div>
            </div>
          </div>
        )}
      </div>
      {voiceConsentOpen && (
        <VoiceConsentDialog
          onClose={() => setVoiceConsentOpen(false)}
          onAllow={() => {
            grantVoiceConsent();
            setVoiceConsentOpen(false);
            void voice.startRecording();
          }}
        />
      )}
    </div>
  );
}
