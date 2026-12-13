import { useCallback, useEffect, useRef, useState } from "react";

// Keep the form's last saved policy on a failed edit, and clear it on a failed read.
export function useSettingsPolicy<T>(
  token: string,
  read: (token: string, signal: AbortSignal) => Promise<T>,
  updateDraft: (policy?: T) => void,
) {
  const [policy, setPolicy] = useState<T>();
  const [busy, setBusy] = useState(true);
  const [saved, setSaved] = useState(false);
  const [error, setError] = useState("");
  const lifetime = useRef<AbortController | null>(null);

  const request = useCallback(async (write?: (signal: AbortSignal) => Promise<T>) => {
    const signal = lifetime.current?.signal;
    if (!signal || signal.aborted) return;
    setBusy(true);
    setError("");
    setSaved(false);
    try {
      const value = write ? await write(signal) : await read(token, signal);
      if (signal.aborted) return;
      updateDraft(value);
      setPolicy(value);
      setSaved(Boolean(write));
    } catch (cause) {
      if (signal.aborted) return;
      if (!write) {
        setPolicy(undefined);
        updateDraft(undefined);
      }
      setError(cause instanceof Error ? cause.message : String(cause));
    } finally {
      if (!signal.aborted) setBusy(false);
    }
  }, [read, token, updateDraft]);

  useEffect(() => {
    const controller = new AbortController();
    lifetime.current = controller;
    void request();
    return () => controller.abort();
  }, [request]);

  return { policy, busy, saved, error, setError, setSaved, request };
}
