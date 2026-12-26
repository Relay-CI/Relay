// Stale-while-revalidate cache. A page that was open before paints from here
// at once and refreshes behind the scenes.
import { useEffect, useRef, useState } from "preact/hooks";
import { errorText } from "./api.ts";

interface Entry {
  data?: unknown;
  error?: string;
  at: number;
  flight?: Promise<unknown>;
  listeners: Set<() => void>;
}

const cache = new Map<string, Entry>();
const FRESH_MS = 4000;

function entry(key: string): Entry {
  let found = cache.get(key);
  if (!found) cache.set(key, (found = { at: 0, listeners: new Set() }));
  return found;
}

function notify(e: Entry) {
  for (const fn of [...e.listeners]) fn();
}

function load<T>(key: string, fetcher: () => Promise<T>): Promise<T> {
  const e = entry(key);
  if (e.flight) return e.flight as Promise<T>;
  const flight = fetcher().then(
    (data) => {
      if (e.flight === flight) Object.assign(e, { data, error: undefined, at: Date.now(), flight: undefined });
      notify(e);
      return data;
    },
    (err) => {
      if (e.flight === flight) Object.assign(e, { error: errorText(err), at: Date.now(), flight: undefined });
      notify(e);
      throw err;
    },
  );
  e.flight = flight;
  return flight;
}

export function prefetch<T>(key: string, fetcher: () => Promise<T>): void {
  const e = entry(key);
  if (e.flight || Date.now() - e.at < 30_000) return;
  load(key, fetcher).catch(() => {});
}

export function setQuery<T>(key: string, data: T): void {
  const e = entry(key);
  // A slower request that started earlier must not overwrite this value.
  Object.assign(e, { data, error: undefined, at: Date.now(), flight: undefined });
  notify(e);
}

export function clearQueries(): void {
  for (const e of cache.values()) Object.assign(e, { data: undefined, error: undefined, at: 0, flight: undefined });
}

export interface Query<T> {
  data: T | undefined;
  error: string | undefined;
  /** True only while there is nothing to show yet. */
  loading: boolean;
  refresh: () => Promise<T>;
}

/** `key` null means "not now". `poll` pauses while the tab is hidden. */
export function useQuery<T>(key: string | null, fetcher: () => Promise<T>, options: { poll?: number } = {}): Query<T> {
  const [, bump] = useState(0);
  const latest = useRef(fetcher);
  latest.current = fetcher;
  const { poll } = options;

  useEffect(() => {
    if (key === null) return;
    const e = entry(key);
    const listener = () => bump((n) => n + 1);
    e.listeners.add(listener);
    const revalidate = () => void load(key, () => latest.current()).catch(() => {});
    if (Date.now() - e.at > FRESH_MS) revalidate();
    else listener();
    const onVisible = () => {
      if (document.visibilityState === "visible" && Date.now() - e.at > (poll ?? 30_000)) revalidate();
    };
    document.addEventListener("visibilitychange", onVisible);
    const timer = poll ? setInterval(() => document.visibilityState === "visible" && revalidate(), poll) : undefined;
    return () => {
      e.listeners.delete(listener);
      document.removeEventListener("visibilitychange", onVisible);
      clearInterval(timer);
    };
  }, [key, poll]);

  const e = key === null ? undefined : cache.get(key);
  return {
    data: e?.data as T | undefined,
    error: e?.error,
    loading: key !== null && e?.data === undefined && !e?.error,
    refresh: () => load(key!, () => latest.current()),
  };
}
