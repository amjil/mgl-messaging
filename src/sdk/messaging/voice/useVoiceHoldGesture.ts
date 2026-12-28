import { computed, onBeforeUnmount, ref, watch } from 'vue';
import { MAX_VOICE_DURATION_MS } from './protocol';
import { useVoiceRecorder, type VoiceRecordingResult } from './useVoiceRecorder';

export type VoiceGestureMode = 'idle' | 'holding' | 'cancelling' | 'locked' | 'preview';

const CANCEL_THRESHOLD_PX = 76;
const LOCK_THRESHOLD_PX = 68;
const PERMISSION_DIALOG_MS = 480;
const HOLD_HINT = 'ᠳᠠᠷᠤᠵᠤ ᠶᠠᠷᠢᠬᠤ';

function vibrate(pattern: number | number[]): void {
  if (typeof navigator !== 'undefined' && typeof navigator.vibrate === 'function') {
    try {
      navigator.vibrate(pattern);
    } catch {
      // Ignore unsupported devices
    }
  }
}

export interface UseVoiceHoldGestureOptions {
  maxDurationMs?: number;
  disabled?: () => boolean;
  onBeforeStart?: () => void;
  onSend: (clip: VoiceRecordingResult) => Promise<boolean | void>;
}

export function useVoiceHoldGesture(options: UseVoiceHoldGestureOptions) {
  const recorder = useVoiceRecorder({
    maxDurationMs: options.maxDurationMs ?? MAX_VOICE_DURATION_MS,
  });

  const gestureMode = ref<VoiceGestureMode>('idle');
  const slideX = ref(0);
  const slideY = ref(0);
  const sending = ref(false);
  const hint = ref('');

  let activePointerId: number | null = null;
  let startX = 0;
  let startY = 0;
  let downAt = 0;
  let gestureToken = 0;
  let pointerStillDown = false;
  let starting = false;
  let warningVibrated = false;
  let hintTimer = 0;
  let lastPointerAt = 0;

  const isActive = computed(() => gestureMode.value !== 'idle');
  const cancelProgress = computed(() =>
    Math.max(0, Math.min(1, -slideX.value / CANCEL_THRESHOLD_PX)),
  );
  const lockProgress = computed(() =>
    Math.max(0, Math.min(1, -slideY.value / LOCK_THRESHOLD_PX)),
  );
  const isNearLimit = computed(
    () => recorder.state.value === 'recording' && recorder.remainingSec.value <= 10,
  );

  function showHint(text: string): void {
    hint.value = text;
    window.clearTimeout(hintTimer);
    hintTimer = window.setTimeout(() => {
      hint.value = '';
    }, 2200);
  }

  function resetPointer(): void {
    activePointerId = null;
    pointerStillDown = false;
    slideX.value = 0;
    slideY.value = 0;
  }

  async function dispatchClip(clip: VoiceRecordingResult | null): Promise<void> {
    if (!clip || sending.value) return;
    recorder.stopPreview();
    sending.value = true;
    const token = gestureToken;
    try {
      const res = await options.onSend(clip);
      if (res !== false && token === gestureToken) {
        recorder.cancel();
        gestureMode.value = 'idle';
      }
    } finally {
      sending.value = false;
    }
  }

  async function startLocked(): Promise<void> {
    const token = ++gestureToken;
    starting = true;
    const ok = await recorder.start();
    if (token !== gestureToken) return;
    starting = false;
    if (ok) {
      gestureMode.value = 'locked';
    } else if (recorder.error.value) {
      showHint(recorder.error.value);
    }
  }

  async function onTriggerPointerDown(e: PointerEvent): Promise<void> {
    lastPointerAt = performance.now();
    if (options.disabled?.() || sending.value || starting) return;
    if (e.button !== 0 && e.pointerType === 'mouse') return;
    if (gestureMode.value !== 'idle') return;

    e.stopPropagation();
    options.onBeforeStart?.();
    hint.value = '';
    warningVibrated = false;

    // Desktop mouse click: enter hands-free locked mode directly
    if (e.pointerType === 'mouse') {
      await startLocked();
      return;
    }

    // Touch / pen: Hold-to-Talk with slide-left cancel and slide-up lock
    const target = e.currentTarget as HTMLElement | null;
    try {
      target?.setPointerCapture?.(e.pointerId);
    } catch {
      // Ignore capture errors
    }

    activePointerId = e.pointerId;
    pointerStillDown = true;
    startX = e.clientX;
    startY = e.clientY;
    downAt = performance.now();
    slideX.value = 0;
    slideY.value = 0;
    const token = ++gestureToken;
    starting = true;

    const ok = await recorder.start();
    const startLatency = performance.now() - downAt;

    // cancel() already released the recorder for this gesture.
    if (token !== gestureToken) return;
    starting = false;

    if (!ok) {
      resetPointer();
      gestureMode.value = 'idle';
      if (recorder.error.value) showHint(recorder.error.value);
      return;
    }

    // If the OS microphone permission dialog interrupted the hold, abort cleanly so user can re-hold
    if (!pointerStillDown && startLatency > PERMISSION_DIALOG_MS) {
      recorder.cancel();
      resetPointer();
      gestureMode.value = 'idle';
      showHint(HOLD_HINT);
      return;
    }

    if (!pointerStillDown) {
      recorder.cancel();
      resetPointer();
      gestureMode.value = 'idle';
      showHint(HOLD_HINT);
      return;
    }

    vibrate(15);
    gestureMode.value = 'holding';
  }

  /** Keyboard / assistive-tech activation (click without a pointer) enters locked mode. */
  async function onTriggerClick(e: MouseEvent): Promise<void> {
    if (e.detail !== 0 || performance.now() - lastPointerAt < 600) return;
    if (options.disabled?.() || sending.value || starting || gestureMode.value !== 'idle') return;
    options.onBeforeStart?.();
    hint.value = '';
    warningVibrated = false;
    await startLocked();
  }

  function onTriggerPointerMove(e: PointerEvent): void {
    if (activePointerId !== e.pointerId) return;
    if (gestureMode.value !== 'holding' && gestureMode.value !== 'cancelling') return;

    const dx = Math.min(0, e.clientX - startX);
    const dy = Math.min(0, e.clientY - startY);

    // Dominant axis lock prevents accidental lock while sliding left to cancel
    if (Math.abs(dx) >= Math.abs(dy)) {
      slideX.value = Math.max(-120, dx);
      slideY.value = 0;

      const wantCancel = -slideX.value >= CANCEL_THRESHOLD_PX;
      if (wantCancel && gestureMode.value !== 'cancelling') {
        gestureMode.value = 'cancelling';
        vibrate(20);
      } else if (!wantCancel && gestureMode.value === 'cancelling') {
        gestureMode.value = 'holding';
      }
    } else {
      slideY.value = Math.max(-110, dy);
      slideX.value = 0;

      if (gestureMode.value === 'cancelling') {
        gestureMode.value = 'holding';
      }
      if (-slideY.value >= LOCK_THRESHOLD_PX) {
        gestureMode.value = 'locked';
        resetPointer();
        vibrate([12, 30, 12]);
      }
    }
  }

  async function onTriggerPointerUp(e: PointerEvent): Promise<void> {
    lastPointerAt = performance.now();
    if (activePointerId !== e.pointerId) return;
    const mode = gestureMode.value;
    resetPointer();

    if (mode === 'cancelling') {
      recorder.cancel();
      gestureMode.value = 'idle';
      return;
    }

    if (mode !== 'holding') return;

    const token = gestureToken;
    const clip = await recorder.stop();
    if (token !== gestureToken) return;
    if (!clip) {
      gestureMode.value = 'idle';
      showHint(HOLD_HINT);
      return;
    }

    await dispatchClip(clip);
  }

  function onTriggerPointerCancel(e: PointerEvent): void {
    if (activePointerId !== e.pointerId) return;
    const mode = gestureMode.value;
    resetPointer();
    if (mode === 'holding' || mode === 'cancelling') {
      recorder.cancel();
      gestureMode.value = 'idle';
    }
  }

  async function stopToPreview(): Promise<void> {
    if (sending.value) return;
    const token = gestureToken;
    const clip = await recorder.stop();
    if (token !== gestureToken) return;
    if (clip) {
      gestureMode.value = 'preview';
    } else {
      gestureMode.value = 'idle';
      if (recorder.error.value) showHint(recorder.error.value);
    }
  }

  async function sendLockedOrPreview(): Promise<void> {
    if (sending.value || options.disabled?.()) return;
    const token = gestureToken;
    const clip =
      recorder.state.value === 'recording' ? await recorder.stop() : recorder.recording.value;
    if (token !== gestureToken) return;
    if (!clip) {
      gestureMode.value = 'idle';
      if (recorder.error.value) showHint(recorder.error.value);
      return;
    }
    await dispatchClip(clip);
  }

  function cancel(): void {
    gestureToken += 1;
    starting = false;
    resetPointer();
    recorder.cancel();
    gestureMode.value = 'idle';
  }

  // If 60s hard cap auto-stops recording while finger is still down, transition cleanly to preview
  watch(
    () => recorder.state.value,
    (st) => {
      if (st === 'preview' && (gestureMode.value === 'holding' || gestureMode.value === 'locked')) {
        gestureMode.value = 'preview';
        resetPointer();
        vibrate([15, 40, 15]);
      } else if (st === 'idle' && gestureMode.value !== 'idle' && !starting) {
        resetPointer();
        gestureMode.value = 'idle';
      }
    },
  );

  watch(isNearLimit, (near) => {
    if (near && !warningVibrated) {
      warningVibrated = true;
      vibrate(15);
    }
  });

  onBeforeUnmount(() => {
    window.clearTimeout(hintTimer);
    cancel();
  });

  return {
    recorder,
    gestureMode,
    isActive,
    isNearLimit,
    slideX,
    slideY,
    cancelProgress,
    lockProgress,
    sending,
    hint,
    onTriggerPointerDown,
    onTriggerPointerMove,
    onTriggerPointerUp,
    onTriggerPointerCancel,
    onTriggerClick,
    stopToPreview,
    sendLockedOrPreview,
    cancel,
  };
}
