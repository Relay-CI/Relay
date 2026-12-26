// A small path router. Pages load as separate chunks; the current page stays
// on screen until the next one is ready, so navigation never shows a blank.
import type { ComponentChildren, JSX } from "preact";
import { useEffect, useState } from "preact/hooks";

export const BASE = "/dashboard";

export interface Location {
  path: string;
  search: URLSearchParams;
}

function read(): Location {
  const path = window.location.pathname.startsWith(BASE) ? window.location.pathname.slice(BASE.length) : window.location.pathname;
  return { path: `/${path.replace(/^\/+|\/+$/g, "")}`, search: new URLSearchParams(window.location.search) };
}

let current = read();
const listeners = new Set<() => void>();
let guard: (() => Promise<boolean>) | null = null;

function emit() {
  current = read();
  for (const fn of [...listeners]) fn();
}

/** Asks before leaving a page with unsaved edits. Returns a release function. */
export function setLeaveGuard(fn: () => Promise<boolean>): () => void {
  guard = fn;
  return () => {
    if (guard === fn) guard = null;
  };
}

export async function navigate(to: string, options: { replace?: boolean; force?: boolean } = {}): Promise<void> {
  const url = BASE + (to.startsWith("/") ? to : `/${to}`);
  if (url === window.location.pathname + window.location.search) return;
  if (guard && !options.force && !(await guard())) return;
  if (options.replace) window.history.replaceState(null, "", url);
  else window.history.pushState(null, "", url);
  emit();
  if (!options.replace) document.getElementById("main")?.scrollTo(0, 0);
}

let shownURL = window.location.href;
window.addEventListener("popstate", async () => {
  if (guard) {
    const target = window.location.href;
    // The browser already moved: put the address back while the question is open.
    window.history.pushState(null, "", shownURL);
    if (!(await guard())) return;
    window.history.pushState(null, "", target);
  }
  emit();
});
listeners.add(() => {
  shownURL = window.location.href;
});

export function getLocation(): Location {
  return current;
}

export function useLocation(): Location {
  const [value, set] = useState(current);
  useEffect(() => {
    const fn = () => set(current);
    listeners.add(fn);
    fn();
    return () => void listeners.delete(fn);
  }, []);
  return value;
}

/** Updates one search parameter in place, for filters worth sharing in a link. */
export function setSearch(patch: Record<string, string | null>): void {
  const search = new URLSearchParams(window.location.search);
  for (const [key, value] of Object.entries(patch)) {
    if (value) search.set(key, value);
    else search.delete(key);
  }
  const query = search.toString();
  window.history.replaceState(null, "", window.location.pathname + (query ? `?${query}` : ""));
  emit();
}

let prefetcher: (to: string) => void = () => {};
export function setPrefetcher(fn: (to: string) => void) {
  prefetcher = fn;
}

type LinkProps = Omit<JSX.IntrinsicElements["a"], "href" | "role"> & { to: string; children?: ComponentChildren };

export function Link({ to, onClick, ...rest }: LinkProps) {
  return (
    <a
      {...rest}
      href={BASE + to}
      onPointerEnter={() => prefetcher(to)}
      onFocus={() => prefetcher(to)}
      onClick={(event) => {
        (onClick as ((e: typeof event) => void) | undefined)?.(event);
        if (event.defaultPrevented || event.button !== 0 || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
        event.preventDefault();
        void navigate(to);
      }}
    />
  );
}
