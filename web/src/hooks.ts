import { useEffect, useRef, useState } from "react";

// useAsync loads data for key (re-running when key changes or reload is
// called) and returns the latest result. "loading" is derived from which
// request the result belongs to, so a slower earlier request never
// overwrites a newer one. On reload the old data stays on screen until the
// new data arrives; for a new key it does not, so one app's data never shows
// under another app's name.
export function useAsync<T>(key: string, fn: () => Promise<T>) {
  const latest = useRef(fn);
  useEffect(() => {
    latest.current = fn;
  });
  const [tick, setTick] = useState(0);
  const [result, setResult] = useState<{ key?: string; tick: number; data?: T; error?: Error }>({ tick: -1 });

  useEffect(() => {
    let current = true;
    latest.current().then(
      (data) => current && setResult({ key, tick, data }),
      (error: Error) => current && setResult({ key, tick, error }),
    );
    return () => {
      current = false;
    };
  }, [key, tick]);

  const sameKey = result.key === key;
  const loading = !sameKey || result.tick !== tick;
  return {
    data: sameKey ? result.data : undefined,
    error: loading ? undefined : result.error,
    loading,
    reload: () => setTick((t) => t + 1),
  };
}
