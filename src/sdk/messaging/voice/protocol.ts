export const MAX_VOICE_DURATION_MS = 60_000;
export const MIN_VOICE_DURATION_MS = 800;
export const VOICE_BAR_COUNT = 22;

export interface VoiceMetadata {
  kind: 'voice';
  duration_ms: number;
  mime_type: string;
  waveform: number[];
  original_name?: string;
  file_size?: number;
}

export interface VoiceAttachmentLike {
  attachment_id?: string;
  storage_file_id?: string;
  attachment_type?: string;
  metadata?: Record<string, unknown>;
}

const MIME_CANDIDATES = [
  'audio/webm;codecs=opus',
  'audio/webm',
  'audio/mp4;codecs=mp4a.40.2',
  'audio/mp4',
  'audio/ogg;codecs=opus',
  'audio/ogg',
];

let activeStopper: (() => void) | null = null;

/** Registers a global audio stopper so recording, preview, and playback stay mutually exclusive. */
export function claimVoicePlayback(stopper: () => void): void {
  if (activeStopper && activeStopper !== stopper) {
    activeStopper();
  }
  activeStopper = stopper;
}

export function releaseVoicePlayback(stopper: () => void): void {
  if (activeStopper === stopper) {
    activeStopper = null;
  }
}

export function stopAllVoicePlayback(): void {
  if (activeStopper) {
    const fn = activeStopper;
    activeStopper = null;
    fn();
  }
}

export function pickRecorderMimeType(): string {
  if (typeof MediaRecorder === 'undefined' || typeof MediaRecorder.isTypeSupported !== 'function') {
    return '';
  }
  for (const mime of MIME_CANDIDATES) {
    if (MediaRecorder.isTypeSupported(mime)) return mime;
  }
  return '';
}

export function stripMimeParams(raw: string): string {
  return (raw || '').split(';')[0].trim().toLowerCase() || 'audio/webm';
}

export function extensionForAudioMime(mime: string): string {
  const base = stripMimeParams(mime);
  if (base === 'audio/mp4' || base === 'audio/aac' || base === 'audio/x-m4a') return 'm4a';
  if (base === 'audio/ogg') return 'ogg';
  if (base === 'audio/mpeg') return 'mp3';
  if (base === 'audio/wav') return 'wav';
  return 'webm';
}

export function formatVoiceDuration(ms: number): string {
  const clamped = Math.max(0, Math.min(MAX_VOICE_DURATION_MS, Math.round(ms)));
  const totalSec = Math.round(clamped / 1000);
  const mins = Math.floor(totalSec / 60);
  const secs = totalSec % 60;
  return `${mins}:${String(secs).padStart(2, '0')}`;
}

export function normalizeWaveform(samples: number[], targetCount = VOICE_BAR_COUNT): number[] {
  if (!Array.isArray(samples) || samples.length === 0) {
    return Array.from({ length: targetCount }, (_, i) =>
      Number((0.25 + 0.35 * Math.abs(Math.sin(i * 0.7))).toFixed(2)),
    );
  }
  const out: number[] = [];
  const step = samples.length / targetCount;
  for (let i = 0; i < targetCount; i++) {
    const start = Math.floor(i * step);
    const end = Math.max(start + 1, Math.floor((i + 1) * step));
    let peak = 0;
    for (let j = start; j < end && j < samples.length; j++) {
      if (samples[j] > peak) peak = samples[j];
    }
    out.push(Number(Math.max(0.14, Math.min(1, peak)).toFixed(2)));
  }
  return out;
}

export function parseWaveform(raw: unknown, fallbackCount = VOICE_BAR_COUNT): number[] {
  if (!Array.isArray(raw) || raw.length === 0) {
    return normalizeWaveform([], fallbackCount);
  }
  const nums = raw
    .map((v) => (typeof v === 'number' && Number.isFinite(v) ? v : 0.2))
    .slice(0, 64);
  return normalizeWaveform(nums, fallbackCount);
}

export function isVoiceAttachment(att: VoiceAttachmentLike | null | undefined): boolean {
  if (!att || att.metadata?.unavailable) return false;
  if (att.metadata?.kind === 'voice') return true;
  if (att.attachment_type === 'audio' || att.attachment_type === 'voice') return true;
  return String(att.metadata?.mime_type || '').startsWith('audio/');
}

export function extractVoiceMeta(
  att?: VoiceAttachmentLike | null,
  content?: Record<string, unknown> | null,
): { durationMs: number; waveform: number[]; mimeType: string } {
  const voiceObj = content?.voice as
    | { duration_ms?: unknown; waveform?: unknown; mime_type?: unknown }
    | undefined;
  const fromAtt = Number(att?.metadata?.duration_ms ?? 0);
  const fromContent = Number(voiceObj?.duration_ms ?? 0);
  const durationMs =
    Number.isFinite(fromAtt) && fromAtt > 0
      ? fromAtt
      : Number.isFinite(fromContent) && fromContent > 0
        ? fromContent
        : 0;

  const rawWave = Array.isArray(att?.metadata?.waveform)
    ? att?.metadata?.waveform
    : voiceObj?.waveform;
  const mimeType = String(att?.metadata?.mime_type || voiceObj?.mime_type || 'audio/webm');

  return {
    durationMs: Math.min(MAX_VOICE_DURATION_MS, Math.max(0, Math.round(durationMs))),
    waveform: parseWaveform(rawWave),
    mimeType,
  };
}
