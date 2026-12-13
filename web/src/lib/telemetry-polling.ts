export type PollSchedule = { intervalMs: number; adaptive: boolean };

// Periodic reads start after the previous read settles. User actions, terminal
// traffic and server-sent events do not wait for this timer.
export function pollWhileVisible(refresh: (signal: AbortSignal) => Promise<unknown>, schedule: PollSchedule | number, initialDelay = 0) {
  const {intervalMs, adaptive} = typeof schedule === "number" ? {intervalMs: schedule, adaptive: false} : schedule;
  const controller = new AbortController();
  let stopped = false;
  let running = false;
  let lastInput = Date.now();
  let lastFinished = 0;
  let failures = 0;
  let timer: number | undefined;

  async function poll() {
    window.clearTimeout(timer);
    if (stopped || running || document.hidden) return;
    running = true;
    const start = Date.now();
    try {
      const result = await refresh(controller.signal);
      failures = result === false ? failures + 1 : 0;
    } catch {
      failures++;
    } finally {
      running = false;
      lastFinished = Date.now();
      let delay = intervalMs;
      if (adaptive) {
        const idle = lastFinished - lastInput;
        const idleFactor = idle >= 300_000 ? 4 : idle >= 60_000 ? 2 : 1;
        const errorFactor = 2 ** Math.min(failures, 5);
        delay = Math.min(300_000, Math.max(intervalMs * Math.max(idleFactor, errorFactor), (lastFinished - start) * 3) * (0.9 + Math.random() * 0.1));
      }
      if (!stopped && !document.hidden) timer = window.setTimeout(poll, delay);
    }
  }
  function visibility() {
    window.clearTimeout(timer);
    lastInput = Date.now();
    if (!document.hidden) void poll();
  }
  function activity() {
    const now = Date.now();
    const wasIdle = now - lastInput >= 60_000;
    lastInput = now;
    if (wasIdle && !failures && now - lastFinished >= intervalMs) void poll();
  }
  document.addEventListener("visibilitychange", visibility);
  if (adaptive) {
    document.addEventListener("pointerdown", activity, {passive: true});
    document.addEventListener("keydown", activity);
    document.addEventListener("wheel", activity, {passive: true});
  }
  if (initialDelay) timer = window.setTimeout(poll, initialDelay);
  else queueMicrotask(poll);
  return () => {
    stopped = true;
    controller.abort();
    window.clearTimeout(timer);
    document.removeEventListener("visibilitychange", visibility);
    document.removeEventListener("pointerdown", activity);
    document.removeEventListener("keydown", activity);
    document.removeEventListener("wheel", activity);
  };
}

// A background tab releases its stream slot. Every connection has a separate
// signal, so a late close from a hidden tab cannot schedule a duplicate retry.
export function watchWhileVisible(connect: (signal: AbortSignal) => Promise<void>, disconnected?: () => void) {
  let connection: AbortController | undefined;
  let timer: number | undefined;
  let failures = 0;
  let stopped = false;
  async function start() {
    if (connection || stopped || document.hidden) return;
    const current = new AbortController();
    connection = current;
    const started = Date.now();
    try { await connect(current.signal); } catch { /* Reconnect after transport failures or EOF. */ }
    if (current.signal.aborted) return;
    connection = undefined;
    disconnected?.();
    failures = Date.now() - started >= 30_000 ? 0 : Math.min(failures + 1, 6);
    const delay = Math.min(60_000, 1500 * 2 ** Math.max(0, failures - 1) * (1 + Math.random() * 0.15));
    timer = window.setTimeout(start, delay);
  }
  function visibility() {
    window.clearTimeout(timer);
    if (document.hidden || stopped) {
      connection?.abort();
      connection = undefined;
    } else {
      failures = 0;
      void start();
    }
  }
  document.addEventListener("visibilitychange", visibility);
  queueMicrotask(start);
  return () => {
    stopped = true;
    visibility();
    document.removeEventListener("visibilitychange", visibility);
  };
}
