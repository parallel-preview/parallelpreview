import type { BoxEvent } from '../api/types';
import { formatDuration } from './time';

type Translate = (key: string, options?: Record<string, unknown>) => string;

// eventText — one activity as a sentence. control stores only the raw content (command, directory, service name, message, description); the verb and language are composed here.
// Commands and builds run by the agent show the note it wrote; records without a note show the raw command.
export function eventText(e: BoxEvent, t: Translate): string {
  const human = e.actor === 'human';
  switch (e.kind) {
    case 'exec': {
      if (human) return t(e.detail === 'background' ? 'timelineExecHumanBackground' : 'timelineExecHuman', { cmd: e.summary });
      const what = e.note || e.summary;
      return e.detail === 'background' ? t('timelineExecBackground', { cmd: what }) : what;
    }
    case 'build':
      if (e.note) return e.detail === 'reused' ? t('timelineBuildReusedNote', { note: e.note }) : e.note;
      return t(e.detail === 'reused' ? 'timelineBuildReused' : 'timelineBuild', { dir: e.target || '/work', cmd: e.summary });
    case 'sync':
      return t('timelineSync', { what: e.summary });
    case 'wire':
      return t(e.detail === 'external' ? 'timelineWireExternal' : 'timelineWireBox', { service: e.summary });
    case 'say':
      return human ? t('timelineHumanSaid', { text: e.summary || t('composerImagesOnly') }) : e.summary;
    case 'start':
      return t('timelineStart', { how: e.summary });
    case 'stop':
      return t('timelineStop');
    case 'takeover':
      if (human) return t('timelineTakeover');
      return e.summary ? t('timelineTakeoverRequested', { note: e.summary }) : t('timelineTakeoverRequestedNoNote');
    case 'return':
      return e.summary ? t('timelineReturnWithNote', { note: e.summary }) : t('timelineReturn');
    case 'shot':
      return shotText(e, t);
    default:
      return e.summary;
  }
}

// shotText — the agent's screenshot or recording step (sandbox_shot). summary is what was captured: screen, window or a URL; detail record means a recording.
// If the agent wrote a note, use it like exec does; older records of batch URL captures read "3 urls", and other unrecognized records show as is.
function shotText(e: BoxEvent, t: Translate): string {
  if (e.note) return e.note;
  if (e.detail === 'record') {
    const sec = e.media?.find((m) => m.kind === 'video')?.durationSec;
    return sec ? t('timelineShotRecord', { length: formatDuration(sec, t) }) : t('timelineShotRecordNoLength');
  }
  if (!e.summary || e.summary === 'screen') return t('timelineShotScreen');
  if (e.summary === 'window') return t('timelineShotWindow');
  const batch = /^(\d+) urls$/.exec(e.summary);
  if (batch) return t('timelineShotPages', { n: Number(batch[1]) });
  return /\s/.test(e.summary) ? e.summary : t('timelineShotPage', { url: e.summary });
}

// eventCommand — the raw command for exec and build, visible when hovering over that row; empty string for other actions.
export function eventCommand(e: BoxEvent): string {
  return e.kind === 'exec' || e.kind === 'build' ? e.summary : '';
}
