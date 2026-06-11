import { useEffect, useRef, useState } from "react";
import type { WatchEvent } from "./types";
import { ApiError } from "./client";

/*
 * useFetch is a deliberately small hook. We track three pieces of
 * state — data, error, loading — and a refresh counter so callers
 * can re-trigger on demand (e.g. after an SSE event).
 *
 * The fetcher is captured by reference; consumers should pass a
 * stable function (define it module-scope or memoize it) to avoid
 * re-fetching every render.
 */
export interface FetchState<T> {
  data: T | null;
  error: Error | null;
  loading: boolean;
  refresh: () => void;
}

export function useFetch<T>(
  fetcher: () => Promise<T>,
  deps: ReadonlyArray<unknown> = [],
): FetchState<T> {
  const [data, setData] = useState<T | null>(null);
  const [error, setError] = useState<Error | null>(null);
  const [loading, setLoading] = useState(true);
  const [tick, setTick] = useState(0);
  // refresh() is a background poll: it must NOT flip `loading`, so
  // consumers that gate render on `loading` don't blank + remount
  // their subtree on the poll cadence (the page flicker that also
  // reset the chart canvases mid-poll). A deps change or first mount
  // DOES show loading. We flag refresh-triggered runs via this ref so
  // the fetch effect can tell them apart.
  const isBackgroundRefresh = useRef(false);

  useEffect(() => {
    let cancelled = false;
    if (!isBackgroundRefresh.current) {
      setLoading(true);
    }
    isBackgroundRefresh.current = false;
    fetcher()
      .then((v) => {
        if (!cancelled) {
          setData(v);
          setError(null);
        }
      })
      .catch((e: unknown) => {
        if (!cancelled) {
          setError(e instanceof Error ? e : new Error(String(e)));
        }
      })
      .finally(() => {
        if (!cancelled) setLoading(false);
      });
    return () => {
      cancelled = true;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [...deps, tick]);

  return {
    data,
    error,
    loading,
    refresh: () => {
      isBackgroundRefresh.current = true;
      setTick((t) => t + 1);
    },
  };
}

/*
 * useStream connects to /api/stream (Server-Sent Events) and calls
 * `onEvent` for every received WatchEvent. It tracks a connected
 * boolean for the "Live Connection" pill in the top app bar.
 *
 * EventSource auto-reconnects on transient drops, but on hard
 * errors (e.g. 401/500) the browser emits an `error` event without
 * reconnecting. We surface that as `connected = false`; the
 * component can render the "Live connection lost" banner from
 * PRD §6.9.
 */
export interface StreamState {
  connected: boolean;
  lastError: Event | null;
}

export function useStream(onEvent: (e: WatchEvent) => void): StreamState {
  const [connected, setConnected] = useState(false);
  const [lastError, setLastError] = useState<Event | null>(null);

  // Hold the latest onEvent in a ref so we can capture it without
  // re-subscribing on every render — re-subscribing would tear
  // down the SSE connection and miss events.
  const handlerRef = useRef(onEvent);
  handlerRef.current = onEvent;

  useEffect(() => {
    const es = new EventSource("/api/stream");
    es.onopen = () => {
      setConnected(true);
      setLastError(null);
    };
    es.onmessage = (msg) => {
      try {
        const ev = JSON.parse(msg.data) as WatchEvent;
        handlerRef.current(ev);
      } catch {
        // Drop malformed payloads — they're a backend bug, not a user bug.
      }
    };
    es.onerror = (err) => {
      setConnected(false);
      setLastError(err);
    };
    return () => es.close();
  }, []);

  return { connected, lastError };
}

/*
 * isUnreachable distinguishes the "Prometheus not configured" 503
 * from other API errors. PRD §6.9 says Prometheus tiles should
 * degrade gracefully to "—" without taking the whole page down.
 */
export function isPrometheusUnreachable(err: Error | null): boolean {
  return err instanceof ApiError && err.status === 503;
}

/*
 * isForbidden distinguishes the misinstall (RBAC missing on the
 * dashboard SA) from other failures. PRD §6.9 maps this to the
 * "apply the chart's RBAC manifests" banner.
 */
export function isForbidden(err: Error | null): boolean {
  return err instanceof ApiError && err.status === 403;
}

/*
 * isNotFound flags a 404 — typically a MigrationRun CR that was
 * deleted while its detail page (or a sub-panel polling it) was still
 * open. Panels use this to render a calm "this run no longer exists"
 * note instead of a raw "404: migrationrun not found" error string.
 */
export function isNotFound(err: Error | null): boolean {
  return err instanceof ApiError && err.status === 404;
}
