import { computed, onBeforeUnmount, ref } from 'vue';
import {
  claimVoicePlayback,
  extensionForAudioMime,
  MAX_VOICE_DURATION_MS,
  MIN_VOICE_DURATION_MS,
  normalizeWaveform,
  pickRecorderMimeType,
  releaseVoicePlayback,
  stopAllVoicePlayback,
  stripMimeParams,
  VOICE_BAR_COUNT,
} from './protocol';

export type VoiceRecorderState = 'idle' | 'recording' | 'preview';

export interface VoiceRecordingResult {
  file: File;
  previewUrl: string;
  durationMs: number;
  mimeType: string;
  waveform: number[];
}

export function useVoiceRecorder(options?: { maxDurationMs?: number }) {
  const maxDurationMs = Math.min(
    MAX_VOICE_DURATION_MS,
    Math.max(5_000, options?.maxDurationMs ?? MAX_VOICE_DURATION_MS),
  );

  const state = ref<VoiceRecorderState>('idle');
  const elapsedMs = ref(0);
  const liveBars = ref<number[]>(Array.from({ length: VOICE_BAR_COUNT }, () => 0.16));
  const recording = ref<VoiceRecordingResult | null>(null);
  const previewPlaying = ref(false);
  const error = ref('');

  const supported = computed(
    () =>
      typeof window !== 'undefined' &&
      typeof navigator !== 'undefined' &&
      Boolean(navigator.mediaDevices?.getUserMedia) &&
      typeof MediaRecorder !== 'undefined',
  );

  const remainingSec = computed(() =>
    Math.max(0, Math.ceil((maxDurationMs - elapsedMs.value) / 1000)),
  );

  let mediaStream: MediaStream | null = null;
  let recorder: MediaRecorder | null = null;
  let audioCtx: AudioContext | null = null;
  let analyser: AnalyserNode | null = null;
  let previewAudio: HTMLAudioElement | null = null;
  let previewToken = 0;
  let chunks: Blob[] = [];
  let rawLevels: number[] = [];
  let startedAt = 0;
  let tickTimer = 0;
  let starting = false;
  let session = 0;
  let stopResolvers: Array<(res: VoiceRecordingResult | null) => void> = [];

  function stopPreview(): void {
    previewToken++;
    if (previewAudio) {
      previewAudio.pause();
      previewAudio.currentTime = 0;
    }
    previewPlaying.value = false;
    releaseVoicePlayback(stopPreview);
  }

  function togglePreview(): void {
    const url = recording.value?.previewUrl;
    if (!url) return;
    if (previewPlaying.value) {
      stopPreview();
      return;
    }
    claimVoicePlayback(stopPreview);
    if (!previewAudio) {
      const el = new Audio();
      el.addEventListener('ended', () => {
        previewPlaying.value = false;
        releaseVoicePlayback(stopPreview);
      });
      el.addEventListener('pause', () => {
        if (el.paused) previewPlaying.value = false;
      });
      previewAudio = el;
    }
    const el = previewAudio;
    if (el.src !== url) el.src = url;
    const token = ++previewToken;
    void el
      .play()
      .then(() => {
        if (token !== previewToken) return;
        previewPlaying.value = !el.paused;
      })
      .catch(() => {
        if (token !== previewToken) return;
        previewPlaying.value = false;
        releaseVoicePlayback(stopPreview);
      });
  }

  function releaseHardware(): void {
    window.clearInterval(tickTimer);
    tickTimer = 0;
    if (mediaStream) {
      for (const track of mediaStream.getTracks()) track.stop();
      mediaStream = null;
    }
    if (audioCtx) {
      void audioCtx.close().catch(() => {});
      audioCtx = null;
    }
    analyser = null;
    recorder = null;
  }

  function revokePreview(): void {
    stopPreview();
    if (recording.value?.previewUrl) {
      URL.revokeObjectURL(recording.value.previewUrl);
    }
    recording.value = null;
  }

  function flushStopResolvers(result: VoiceRecordingResult | null): void {
    const pending = stopResolvers;
    stopResolvers = [];
    for (const resolve of pending) resolve(result);
  }

  function sampleAmplitude(): number {
    if (!analyser) return 0.24;
    if (audioCtx && audioCtx.state === 'suspended') {
      void audioCtx.resume().catch(() => {});
    }
    const buf = new Uint8Array(analyser.fftSize);
    analyser.getByteTimeDomainData(buf);
    let sumSq = 0;
    let peak = 0;
    for (let i = 0; i < buf.length; i++) {
      const norm = Math.abs(buf[i] - 128) / 128;
      sumSq += norm * norm;
      if (norm > peak) peak = norm;
    }
    const rms = Math.sqrt(sumSq / buf.length);
    const boosted = rms * 4.2 + peak * 0.9;
    return Math.max(0.12, Math.min(1, Math.pow(boosted, 0.7)));
  }

  async function start(): Promise<boolean> {
    error.value = '';
    if (!supported.value) {
      error.value =
        typeof window !== 'undefined' && !window.isSecureContext
          ? 'Voice recording requires HTTPS or localhost'
          : 'Voice recording is not supported in this browser';
      return false;
    }
    if (state.value === 'recording') return true;
    if (starting) return false;

    stopAllVoicePlayback();
    revokePreview();
    releaseHardware();
    state.value = 'idle';
    chunks = [];
    rawLevels = [];
    elapsedMs.value = 0;
    liveBars.value = Array.from({ length: VOICE_BAR_COUNT }, () => 0.16);

    const current = ++session;
    starting = true;
    let stream: MediaStream;
    try {
      stream = await navigator.mediaDevices.getUserMedia({
        audio: {
          echoCancellation: true,
          noiseSuppression: true,
          autoGainControl: true,
        },
      });
    } catch (err) {
      if (current !== session) return false;
      starting = false;
      const name = (err as { name?: string })?.name || '';
      error.value =
        name === 'NotAllowedError' || name === 'PermissionDeniedError'
          ? 'Microphone permission denied'
          : 'Unable to access microphone';
      return false;
    }

    // Cancelled or unmounted while the permission prompt was pending.
    if (current !== session) {
      for (const track of stream.getTracks()) track.stop();
      return false;
    }
    starting = false;
    mediaStream = stream;

    const chosenMime = pickRecorderMimeType();
    let rec: MediaRecorder;
    try {
      try {
        rec = chosenMime
          ? new MediaRecorder(stream, { mimeType: chosenMime, audioBitsPerSecond: 32_000 })
          : new MediaRecorder(stream);
      } catch {
        rec = new MediaRecorder(stream);
      }
    } catch {
      releaseHardware();
      error.value = 'Unable to start voice recording';
      return false;
    }
    recorder = rec;

    try {
      const AudioCtx =
        window.AudioContext ||
        (window as unknown as { webkitAudioContext?: typeof AudioContext }).webkitAudioContext;
      if (AudioCtx) {
        const ctx = new AudioCtx();
        audioCtx = ctx;
        if (ctx.state === 'suspended') {
          starting = true;
          // resume() may never settle when autoplay is blocked, so cap the wait.
          let waitTimer = 0;
          await Promise.race([
            ctx.resume().catch(() => {}),
            new Promise<void>((resolve) => {
              waitTimer = window.setTimeout(resolve, 300);
            }),
          ]);
          window.clearTimeout(waitTimer);
          if (current !== session) return false;
          starting = false;
        }
        const source = ctx.createMediaStreamSource(stream);
        analyser = ctx.createAnalyser();
        analyser.fftSize = 256;
        analyser.smoothingTimeConstant = 0.55;
        source.connect(analyser);
      }
    } catch {
      analyser = null;
    }

    rec.ondataavailable = (ev: BlobEvent) => {
      if (current !== session) return;
      if (ev.data && ev.data.size > 0) chunks.push(ev.data);
    };

    rec.onstop = () => {
      if (current !== session) return;
      const finalDuration = Math.min(
        maxDurationMs,
        Math.max(elapsedMs.value, Math.round(performance.now() - startedAt)),
      );
      const rawMime = rec.mimeType || chunks[0]?.type || chosenMime || 'audio/webm';
      const cleanMime = stripMimeParams(rawMime);
      const collected = chunks;
      const levels = rawLevels;

      releaseHardware();

      if (finalDuration < MIN_VOICE_DURATION_MS || collected.length === 0) {
        state.value = 'idle';
        elapsedMs.value = 0;
        error.value = 'Recording too short';
        flushStopResolvers(null);
        return;
      }

      const blob = new Blob(collected, { type: cleanMime });
      const ext = extensionForAudioMime(cleanMime);
      const file = new File([blob], `voice-${Date.now()}.${ext}`, { type: cleanMime });
      const previewUrl = URL.createObjectURL(blob);
      const result: VoiceRecordingResult = {
        file,
        previewUrl,
        durationMs: finalDuration,
        mimeType: cleanMime,
        waveform: normalizeWaveform(levels, VOICE_BAR_COUNT),
      };

      recording.value = result;
      elapsedMs.value = finalDuration;
      state.value = 'preview';
      flushStopResolvers(result);
    };

    startedAt = performance.now();
    try {
      rec.start(250);
    } catch {
      session++;
      releaseHardware();
      error.value = 'Unable to start voice recording';
      return false;
    }
    state.value = 'recording';

    tickTimer = window.setInterval(() => {
      const nowElapsed = Math.round(performance.now() - startedAt);
      elapsedMs.value = Math.min(maxDurationMs, nowElapsed);

      const amp = sampleAmplitude();
      rawLevels.push(amp);
      liveBars.value = [...liveBars.value.slice(1), amp];

      if (nowElapsed >= maxDurationMs) {
        void stop();
      }
    }, 60);

    return true;
  }

  function stop(): Promise<VoiceRecordingResult | null> {
    if (state.value === 'preview') {
      return Promise.resolve(recording.value);
    }
    const rec = recorder;
    if (!rec || state.value !== 'recording') {
      return Promise.resolve(null);
    }
    return new Promise((resolve) => {
      stopResolvers.push(resolve);
      window.clearInterval(tickTimer);
      tickTimer = 0;
      // A stop is already in flight; wait for the same onstop.
      if (rec.state === 'inactive') return;
      try {
        rec.stop();
      } catch {
        session++;
        releaseHardware();
        state.value = 'idle';
        elapsedMs.value = 0;
        flushStopResolvers(null);
      }
    });
  }

  function cancel(): void {
    session++;
    starting = false;
    error.value = '';
    if (recorder && recorder.state !== 'inactive') {
      try {
        recorder.stop();
      } catch {
        // Hardware is released below either way.
      }
    }
    releaseHardware();
    revokePreview();
    elapsedMs.value = 0;
    state.value = 'idle';
    flushStopResolvers(null);
  }

  onBeforeUnmount(() => {
    cancel();
    if (previewAudio) {
      previewAudio.removeAttribute('src');
      previewAudio.load();
      previewAudio = null;
    }
  });

  return {
    maxDurationMs,
    supported,
    state,
    elapsedMs,
    remainingSec,
    liveBars,
    recording,
    previewPlaying,
    error,
    start,
    stop,
    cancel,
    togglePreview,
    stopPreview,
  };
}
