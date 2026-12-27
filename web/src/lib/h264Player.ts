import { codecStringOf, isKeyAccessUnit, spsOf } from './h264';

// h264Player.ts: decodes the box's H.264 with WebCodecs and draws it into a canvas.
// Why not JPEGs in an <img>: every MJPEG image is a full frame, so it burns full bandwidth even when the screen is
// still (measured on a box, the same UI for 6 seconds: MJPEG 408 KB, H.264 4 KB).
// Why not <video> with MSE: MSE buffers on its own, while takeover needs "press and see it right away";
// WebCodecs decodes and draws one frame at a time, without a player's buffer.

// H264_PROBE is the config used to ask the browser whether it can decode: High profile, level 4.0.
// x264 with yuv420p produces High; resolution decides the level, and 4.0 covers up to 1920x1080.
const H264_PROBE = 'avc1.640028';

// canDecodeH264 asks the browser whether it can decode; only if so do we request the H.264 stream.
// Asking first means never switching decode paths mid-stream: one connection uses one encoding from start to end.
export async function canDecodeH264(): Promise<boolean> {
  const Decoder = typeof window === 'undefined' ? undefined : window.VideoDecoder;
  if (!Decoder || typeof Decoder.isConfigSupported !== 'function') return false;
  try {
    const res = await Decoder.isConfigSupported({ codec: H264_PROBE });
    return !!res.supported;
  } catch {
    return false;
  }
}

export interface H264PlayerEvents {
  // onFrame is called after each frame is drawn, so the caller can count frames and track size.
  onFrame?: (width: number, height: number) => void;
  onError?: (message: string) => void;
}

export class H264Player {
  readonly canvas: HTMLCanvasElement;
  private ctx: CanvasRenderingContext2D | null;
  private decoder: VideoDecoder | null = null;
  private timestamp = 0;
  private waitingForKey = true;
  private closed = false;
  // The SPS the decoder was last configured with: a key frame with a different SPS (the box changed screen size)
  // means reconfigure.
  private sps: Uint8Array | null = null;

  constructor(private readonly events: H264PlayerEvents = {}) {
    this.canvas = document.createElement('canvas');
    this.canvas.width = 0;
    this.canvas.height = 0;
    this.ctx = this.canvas.getContext('2d');
  }

  get isClosed(): boolean {
    return this.closed;
  }

  // restart: reconnecting after the connection dropped. The new stream starts again from the next key frame and the
  // canvas is reused (it is what is mounted on screen; swapping it would freeze the picture).
  restart(): void {
    this.waitingForKey = true;
  }

  // feed takes one access unit (each binary message from the box is one).
  feed(au: Uint8Array): void {
    if (this.closed) return;
    const key = isKeyAccessUnit(au);
    if (this.waitingForKey) {
      // Joining mid-stream, the first frames are P-frames that cannot be decoded without a starting point; drop them
      // and wait for the next key frame (the box sends one every 2 seconds and repeats SPS/PPS before it).
      if (!key) return;
      if (!this.start(au)) return;
      this.waitingForKey = false;
    } else if (key && this.spsChanged(au)) {
      // The box changed screen size: the first key frame at the new size carries a new SPS; the decoder is
      // reconfigured from it and the canvas resizes in paint.
      if (!this.start(au)) return;
    }
    try {
      this.decoder?.decode(new EncodedVideoChunk({
        type: key ? 'key' : 'delta',
        timestamp: this.timestamp,
        data: au,
      }));
      this.timestamp += 1000;
    } catch (err) {
      this.fail(`decode failed: ${(err as Error)?.message || err}`);
    }
  }

  close(): void {
    this.closed = true;
    try {
      if (this.decoder && this.decoder.state !== 'closed') this.decoder.close();
    } catch {
      // Already closed; nothing to do
    }
    this.decoder = null;
  }

  private spsChanged(au: Uint8Array): boolean {
    const sps = spsOf(au);
    if (!sps || !this.sps) return false;
    return sps.length !== this.sps.length || sps.some((b, i) => b !== this.sps![i]);
  }

  // start configures the decoder from this key frame's SPS; an existing decoder is reconfigured (the next frame must
  // be a key frame, and it is this one).
  private start(keyAu: Uint8Array): boolean {
    const codec = codecStringOf(keyAu);
    if (!codec) {
      this.fail('no SPS in the key frame');
      return false;
    }
    try {
      if (!this.decoder || this.decoder.state === 'closed') {
        this.decoder = new VideoDecoder({
          output: (frame) => this.paint(frame),
          error: (err) => this.fail(err.message),
        });
      }
      // No description means Annex-B (which is what the box sends), so no conversion to avcC.
      this.decoder.configure({ codec, optimizeForLatency: true });
      this.sps = spsOf(keyAu)?.slice() ?? null;
      return true;
    } catch (err) {
      this.fail(`configure ${codec} failed: ${(err as Error)?.message || err}`);
      return false;
    }
  }

  private paint(frame: VideoFrame): void {
    try {
      if (this.closed || !this.ctx) return;
      const w = frame.displayWidth;
      const h = frame.displayHeight;
      if (this.canvas.width !== w || this.canvas.height !== h) {
        this.canvas.width = w;
        this.canvas.height = h;
      }
      this.ctx.drawImage(frame, 0, 0);
      this.events.onFrame?.(w, h);
    } finally {
      frame.close();
    }
  }

  private fail(message: string): void {
    if (this.closed) return;
    this.close();
    this.events.onError?.(message);
  }
}
