import { computed, onBeforeUnmount, ref } from 'vue';
import {
  claimVoicePlayback,
  formatVoiceDuration,
  parseWaveform,
  releaseVoicePlayback,
} from './protocol';

const SPEEDS = [1, 1.5, 2] as const;

export interface UseVoicePlayerOptions {
  messageId: () => string;
  attachmentId: () => string | undefined;
  durationMs: () => number;
  waveform: () => unknown;
  sending?: () => boolean;
  resolveUrl: (msgId: string, attId: string, forceRefresh?: boolean) => Promise<string>;
}

export function useVoicePlayer(options: UseVoicePlayerOptions) {
  const playing = ref(false);
  const loading = ref(false);
  const loadError = ref(false);
  const currentSec = ref(0);
  const detectedDurationSec = ref(0);
  const speedIdx = ref(0);

  const bars = computed(() => parseWaveform(options.waveform()));
  const playbackRate = computed(() => SPEEDS[speedIdx.value]);

  const totalSec = computed(() => {
    const ms = options.durationMs();
    if (ms > 0) return ms / 1000;
    return detectedDurationSec.value > 0 ? detectedDurationSec.value : 0;
  });

  const progress = computed(() => {
    if (totalSec.value <= 0) return 0;
    return Math.max(0, Math.min(1, currentSec.value / totalSec.value));
  });

  const timeLabel = computed(() => {
    if (playing.value || currentSec.value > 0) {
      return formatVoiceDuration(currentSec.value * 1000);
    }
    return formatVoiceDuration(totalSec.value * 1000);
  });

  let audio: HTMLAudioElement | null = null;
  let loadedUrl = '';
  let disposed = false;
  let playToken = 0;
  let dragging = false;

  function stop(): void {
    playToken++;
    if (audio && !audio.paused) {
      audio.pause();
    }
    playing.value = false;
    releaseVoicePlayback(stop);
  }

  function applyRate(el: HTMLAudioElement): void {
    el.defaultPlaybackRate = playbackRate.value;
    el.playbackRate = playbackRate.value;
  }

  function ensureAudio(): HTMLAudioElement {
    if (audio) return audio;
    const el = new Audio();
    el.preload = 'metadata';
    el.addEventListener('loadedmetadata', () => {
      if (Number.isFinite(el.duration) && el.duration > 0) {
        detectedDurationSec.value = el.duration;
      }
      applyRate(el);
    });
    el.addEventListener('timeupdate', () => {
      currentSec.value = el.currentTime;
    });
    el.addEventListener('ended', () => {
      playing.value = false;
      currentSec.value = 0;
      releaseVoicePlayback(stop);
    });
    el.addEventListener('pause', () => {
      if (el.paused) playing.value = false;
    });
    audio = el;
    return el;
  }

  async function loadAndPlay(
    el: HTMLAudioElement,
    msgId: string,
    attId: string,
    token: number,
    forceRefresh: boolean,
  ): Promise<void> {
    if (!loadedUrl || forceRefresh) {
      loading.value = true;
      const resumeAt = currentSec.value;
      const url = await options.resolveUrl(msgId, attId, forceRefresh);
      if (disposed || token !== playToken) return;
      loadedUrl = url;
      el.src = url;
      if (resumeAt > 0) el.currentTime = resumeAt;
    }
    applyRate(el);
    await el.play();
    if (disposed || token !== playToken) return;
    playing.value = true;
  }

  async function togglePlay(): Promise<void> {
    const attId = options.attachmentId();
    if (options.sending?.() || !attId || loading.value) return;

    if (playing.value) {
      stop();
      return;
    }

    claimVoicePlayback(stop);
    const token = ++playToken;
    loadError.value = false;
    const el = ensureAudio();
    const msgId = options.messageId();

    try {
      await loadAndPlay(el, msgId, attId, token, false);
    } catch {
      if (disposed || token !== playToken) return;
      try {
        await loadAndPlay(el, msgId, attId, token, true);
      } catch {
        if (disposed || token !== playToken) return;
        loadedUrl = '';
        loadError.value = true;
        stop();
      }
    } finally {
      loading.value = false;
    }
  }

  function cycleSpeed(): void {
    speedIdx.value = (speedIdx.value + 1) % SPEEDS.length;
    if (audio) applyRate(audio);
  }

  function seekTo(sec: number): void {
    if (!audio || !loadedUrl || totalSec.value <= 0) return;
    audio.currentTime = Math.max(0, Math.min(totalSec.value, sec));
    currentSec.value = audio.currentTime;
  }

  function seekByEvent(e: MouseEvent): void {
    if (!audio || !loadedUrl || totalSec.value <= 0) return;
    const target = e.currentTarget as HTMLElement | null;
    if (!target) return;
    const rect = target.getBoundingClientRect();
    if (rect.height <= 0) return;
    const ratio = Math.max(0, Math.min(1, (e.clientY - rect.top) / rect.height));
    seekTo(ratio * totalSec.value);
  }

  function onSeekPointerDown(e: PointerEvent): void {
    if (!audio || !loadedUrl || totalSec.value <= 0 || e.button !== 0) return;
    // Keep the timeline's drag-to-scroll from taking over the seek gesture.
    e.stopPropagation();
    dragging = true;
    (e.currentTarget as HTMLElement | null)?.setPointerCapture?.(e.pointerId);
    seekByEvent(e);
  }

  function onSeekPointerMove(e: PointerEvent): void {
    if (dragging) seekByEvent(e);
  }

  function onSeekPointerUp(): void {
    dragging = false;
  }

  function onSeekKeyDown(e: KeyboardEvent): void {
    const step =
      e.key === 'ArrowDown' || e.key === 'ArrowRight'
        ? 2
        : e.key === 'ArrowUp' || e.key === 'ArrowLeft'
          ? -2
          : 0;
    if (!step) return;
    e.preventDefault();
    seekTo(currentSec.value + step);
  }

  onBeforeUnmount(() => {
    disposed = true;
    stop();
    if (audio) {
      audio.removeAttribute('src');
      audio.load();
      audio = null;
    }
  });

  return {
    playing,
    loading,
    loadError,
    currentSec,
    totalSec,
    progress,
    bars,
    playbackRate,
    timeLabel,
    togglePlay,
    stop,
    cycleSpeed,
    seekByEvent,
    onSeekPointerDown,
    onSeekPointerMove,
    onSeekPointerUp,
    onSeekKeyDown,
  };
}
