// Log streams. The server sends server-sent events; fetch is used instead of
// EventSource because a finished log must not reconnect and start again.
import { useEffect, useState } from "preact/hooks";
import { getRuntimeTargets, type RuntimeTarget } from "./api.ts";
import {
  EMPTY_RUNTIME_LANE_STATE,
  humanizeRuntimeStreamError,
  isRuntimeOfflineError,
  normalizeRuntimeLaneState,
  parseRuntimeLogEntry,
  sinceISO,
  stripAnsi,
  type RuntimeLaneState,
  type RuntimeLogEntry,
} from "./format.ts";
import { createFrameParser, type Frame } from "./frames.ts";
import type { Lane } from "./store.ts";

async function readStream(url: string, signal: AbortSignal, onOpen: () => void, onFrames: (frames: Frame[]) => void) {
  const res = await fetch(url, { credentials: "include", signal });
  if (!res.ok || !res.body) {
    const json = (res.headers.get("content-type") ?? "").includes("application/json");
    const body = json ? (await res.json())?.error : await res.text();
    throw new Error(String(body || `The server answered with HTTP ${res.status}.`));
  }
  onOpen();
  const reader = res.body.getReader();
  const decoder = new TextDecoder();
  const parse = createFrameParser();
  for (;;) {
    const { value, done } = await reader.read();
    if (done) return;
    const frames = parse(decoder.decode(value, { stream: true }));
    if (frames.length) onFrames(frames);
  }
}

/** Collects lines and hands them over once per frame, however fast they come. */
function batcher<T>(limit: number, commit: (update: (old: T[]) => T[]) => void) {
  let pending: T[] = [];
  let timer: ReturnType<typeof setTimeout> | undefined;
  return {
    push(items: T[]) {
      pending.push(...items);
      timer ??= setTimeout(() => {
        timer = undefined;
        const batch = pending;
        pending = [];
        commit((old) => [...old, ...batch].slice(-limit));
      }, 50);
    },
    stop() {
      clearTimeout(timer);
    },
  };
}

export type StreamStatus = "idle" | "connecting" | "live" | "complete" | "offline" | "error" | (string & {});

export function useDeployLog(id: string): { lines: string[]; status: StreamStatus; error: string } {
  const [lines, setLines] = useState<string[]>([]);
  const [status, setStatus] = useState<StreamStatus>("connecting");
  const [error, setError] = useState("");
  useEffect(() => {
    const controller = new AbortController();
    const batch = batcher<string>(4000, setLines);
    setLines([]);
    setError("");
    setStatus("connecting");
    readStream(
      `/api/logs/stream/${encodeURIComponent(id)}`,
      controller.signal,
      () => setStatus("live"),
      (frames) => {
        const next: string[] = [];
        for (const { event, data } of frames) {
          if (event !== "deploy-status") next.push(stripAnsi(data));
          else {
            try {
              setStatus(JSON.parse(data).status || "complete");
            } catch {
              setStatus(data || "complete");
            }
          }
        }
        if (next.length) batch.push(next);
      },
    )
      .then(() => setStatus((old) => (old === "live" ? "complete" : old)))
      .catch((err: Error) => {
        if (controller.signal.aborted) return;
        setStatus("error");
        setError(err.message);
      });
    return () => {
      controller.abort();
      batch.stop();
    };
  }, [id]);
  return { lines, status, error };
}

interface Targets {
  scope: string;
  list: RuntimeTarget[];
  fallback: string;
  lane: RuntimeLaneState;
  error: string;
}

const NO_TARGETS: Targets = { scope: "", list: [], fallback: "", lane: EMPTY_RUNTIME_LANE_STATE, error: "" };

export function useRuntimeLog(selected: Lane | undefined, targetId: string, period: string) {
  const [targets, setTargets] = useState<Targets>(NO_TARGETS);
  const [lines, setLines] = useState<RuntimeLogEntry[]>([]);
  const [status, setStatus] = useState<StreamStatus>("idle");
  const [error, setError] = useState("");
  const [attempt, setAttempt] = useState(0);

  const { app = "", env = "", branch = "", stopped } = selected ?? {};
  // Changes when the lane runs something else, not on every live event.
  const scope = selected
    ? JSON.stringify([app, env, branch, stopped, selected.engine, selected.active_slot, selected.standby_slot, selected.replicas, selected.latestDeploy?.id, selected.latestDeploy?.status, attempt])
    : "";

  useEffect(() => {
    if (!scope) return;
    let stale = false;
    getRuntimeTargets(app, env, branch).then(
      (data) => {
        if (stale) return;
        const lane = normalizeRuntimeLaneState(data?.lane, { app, env, branch, stopped });
        setTargets({ scope, list: data?.targets ?? [], fallback: data?.default_target ?? "", lane, error: "" });
      },
      (err: Error) => {
        if (stale) return;
        const lane = normalizeRuntimeLaneState(null, { app, env, branch, stopped });
        setTargets({ ...NO_TARGETS, scope, lane, error: err.message });
      },
    );
    return () => {
      stale = true;
    };
  }, [scope]);

  const ready = targets.scope === scope && scope !== "";
  const target = targets.list.find((t) => t.id === targetId) ?? targets.list.find((t) => t.id === targets.fallback);
  const targetKey = target ? `${target.id}|${target.available}` : "";

  useEffect(() => {
    setLines([]);
    setError(ready ? targets.error : "");
    if (!ready) {
      setStatus("connecting");
      return;
    }
    if (targets.error) {
      setStatus("error");
      return;
    }
    if (!target || !target.available) {
      setStatus("offline");
      return;
    }
    const controller = new AbortController();
    const batch = batcher<RuntimeLogEntry>(500, setLines);
    let label = target.label;
    setStatus("connecting");
    const fail = (message: string) => {
      const text = humanizeRuntimeStreamError(message, targets.lane, target);
      setStatus(isRuntimeOfflineError(text, targets.lane) ? "offline" : "error");
      setError(text);
    };
    const query = new URLSearchParams({ app, env, branch, target: target.id, tail: "300", since: sinceISO(period) });
    readStream(
      `/api/runtime/logs/stream?${query}`,
      controller.signal,
      () => setStatus("live"),
      (frames) => {
        const next: RuntimeLogEntry[] = [];
        for (const { event, data } of frames) {
          if (event === "runtime-target") {
            try {
              label = (JSON.parse(data) as RuntimeTarget).label || label;
            } catch {
              // Keep the label we have.
            }
          } else if (event === "runtime-status") {
            try {
              const parsed = JSON.parse(data) as { status?: string; error?: string };
              if (parsed.status === "error") fail(parsed.error ?? "");
              else setStatus(parsed.status || "complete");
            } catch {
              setStatus(data || "complete");
            }
          } else next.push(parseRuntimeLogEntry(stripAnsi(data), label));
        }
        if (next.length) batch.push(next);
      },
    )
      .then(() => setStatus((old) => (old === "live" ? "complete" : old)))
      .catch((err: Error) => {
        if (!controller.signal.aborted) fail(err.message);
      });
    return () => {
      controller.abort();
      batch.stop();
    };
  }, [ready, scope, targetKey, period]);

  return { targets: targets.list, target, lane: targets.lane, lines, status, error, retry: () => setAttempt((n) => n + 1) };
}
