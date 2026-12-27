import { useCallback, useEffect, useMemo, useState } from 'react';
import { useTranslation } from '../i18n/react';
import { api } from '../api/client';
import { useAuthStore } from '../stores/authStore';
import { isReviewAccessToken, reviewTokenFor } from './reviewAccess';
import { guestId } from './reportSender';
import { eventCommand, eventText } from './boxEvents';
import { mergeMediaSteps, stepKey } from './boxMedia';
import type { BoxEvent, BoxMedia, BoxMessage, BoxMessageImage } from '../api/types';

const REFRESH_MS = 4000;
const LIMIT = 200;

// One timeline item: a message from either side (a bubble; the person's may include images), or an action the platform recorded (one line, with a thumbnail below when there is a recording or screenshot).
export type TimelineItem =
  | { kind: 'msg'; key: string; at: string; sender: 'agent' | 'human'; text: string; images: BoxMessageImage[] }
  | { kind: 'event'; key: string; at: string; text: string; command: string; raw: boolean; actor?: string; eventKind?: string; detail?: string; note?: string; setup?: string; ms?: number; ok: boolean; media?: BoxMedia[] };

// useBoxTimeline: a box's messages and actions in time order (oldest first). A say event is the shadow of a message that already has a bubble, so it is skipped.
export function useBoxTimeline(boxId: string) {
  const { t } = useTranslation();
  const memberToken = useAuthStore((s) => s.session?.token || '');
  const token = reviewTokenFor(boxId) || memberToken;
  const [events, setEvents] = useState<BoxEvent[]>([]);
  const [messages, setMessages] = useState<BoxMessage[]>([]);

  const reload = useCallback(async () => {
    if (!token) return;
    // Someone who came in through a handover link can only read reports sent from this device (by guest id)
    const [ev, ms] = await Promise.allSettled([api.boxEvents(token, boxId, LIMIT), api.boxMessages(token, boxId, LIMIT, isReviewAccessToken(token) ? guestId() : '')]);
    if (ev.status === 'fulfilled') setEvents(ev.value.events);
    if (ms.status === 'fulfilled') setMessages(ms.value.messages);
  }, [boxId, token]);

  useEffect(() => {
    void reload();
    const id = setInterval(() => void reload(), REFRESH_MS);
    return () => clearInterval(id);
  }, [reload]);

  const items = useMemo<TimelineItem[]>(() => {
    const merged: TimelineItem[] = [
      ...messages.filter((m) => !m.report?.id).map((m) => ({ kind: 'msg' as const, key: `m${m.at}${m.sender}`, at: m.at, sender: m.sender, text: m.text, images: m.images })),
      ...events
        .filter((e) => e.kind !== 'say')
        .map((e) => ({
          kind: 'event' as const,
          key: stepKey(e),
          at: e.at,
          actor: e.actor,
          eventKind: e.kind,
          detail: e.detail,
          note: e.note,
          setup: e.setup,
          text: eventText(e, t),
          command: eventCommand(e),
          raw: !!eventCommand(e) && !e.note && e.actor !== 'human',
          ms: e.ms,
          ok: e.ok,
          media: e.media,
        })),
    ];
    return merged.sort((a, b) => Date.parse(a.at) - Date.parse(b.at));
  }, [events, messages, t]);

  // Timeline steps with recordings or screenshots (oldest first): available right away when a thumbnail is opened large, without waiting for the full load
  const mediaSteps = useMemo(() => mergeMediaSteps(events), [events]);

  return { items, reload, mediaSteps, messages };
}
