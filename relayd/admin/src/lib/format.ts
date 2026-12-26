// Pure display helpers shared by the pages.

import type { CompanionConfig, Deploy, EnvInfo } from "./api.ts";

// ── Keys ──────────────────────────────────────────────────────────────────

export function deployKey(app: string, env: string, branch: string): string {
  return `${app}__${env}__${branch}`;
}

// ── Duration + time ───────────────────────────────────────────────────────

export function prettyDuration(ms: number): string {
  if (!Number.isFinite(ms) || ms < 0) return "0ms";
  if (ms < 1000) return `${ms}ms`;
  if (ms < 60000) return `${(ms / 1000).toFixed(ms < 10000 ? 1 : 0)}s`;
  const minutes = Math.floor(ms / 60000);
  const seconds = Math.round((ms % 60000) / 1000);
  return `${minutes}m ${seconds}s`;
}

export function timeAgo(input: string | null | undefined): string {
  if (!input) return "now";
  const value = new Date(input);
  const diff = Math.max(0, Date.now() - value.getTime());
  const sec = Math.floor(diff / 1000);
  if (sec < 60) return `${sec}s`;
  const min = Math.floor(sec / 60);
  if (min < 60) return `${min}m`;
  const hr = Math.floor(min / 60);
  if (hr < 24) return `${hr}h`;
  const day = Math.floor(hr / 24);
  if (day < 30) return `${day}d`;
  const month = Math.floor(day / 30);
  if (month < 12) return `${month}mo`;
  return `${Math.floor(month / 12)}y`;
}

export function formatDateTime(input: string | undefined | null): string {
  if (!input) return "Waiting";
  const value = new Date(input);
  if (!Number.isFinite(value.getTime())) return "Unknown";
  return new Intl.DateTimeFormat(undefined, {
    month: "short",
    day: "numeric",
    hour: "numeric",
    minute: "2-digit",
  }).format(value);
}

export function deployDurationMs(deploy: Deploy): number {
  if (!deploy?.started_at || !deploy?.ended_at) return 0;
  return Math.max(
    0,
    new Date(deploy.ended_at).getTime() - new Date(deploy.started_at).getTime(),
  );
}

export function deployDurationLabel(deploy: Deploy): string {
  const duration = deployDurationMs(deploy);
  if (duration) return prettyDuration(duration);
  return ACTIVE_STATUSES.has(deploy?.status) ? "Running" : "–";
}

// ── URL helpers ───────────────────────────────────────────────────────────

export function computePreviewURL(
  envInfo: EnvInfo | undefined | null,
  deploy: Deploy | undefined | null,
): string {
  if (deploy?.preview_url) return deploy.preview_url;
  if (envInfo?.public_host) return `https://${envInfo.public_host}`;
  if (envInfo?.host_port) {
    return `${typeof window !== "undefined" ? window.location.protocol : "http:"}//${typeof window !== "undefined" ? window.location.hostname : "localhost"}:${envInfo.host_port}`;
  }
  return "";
}

export function computeConfiguredURL(
  envInfo: Partial<EnvInfo> | undefined | null,
): string {
  if (envInfo?.public_host) return `https://${envInfo.public_host}`;
  if ((envInfo?.mode || "port") === "port" && envInfo?.host_port) {
    return `${typeof window !== "undefined" ? window.location.protocol : "http:"}//${typeof window !== "undefined" ? window.location.hostname : "localhost"}:${envInfo.host_port}`;
  }
  return "";
}

// ── Format helpers ────────────────────────────────────────────────────────

export function formatPercent(value: number): string {
  if (!Number.isFinite(value)) return "0%";
  return `${Math.round(value)}%`;
}

export function formatCommitSHA(value: string | undefined): string {
  return value ? value.slice(0, 7) : "manual";
}

export function shortImageTag(image: string | undefined): string {
  if (!image) return "–";
  const last = image.split(":").pop() ?? image;
  return last.length > 14 ? last.slice(0, 14) : last;
}

// ── Deploy status helpers ─────────────────────────────────────────────────

export const ACTIVE_STATUSES = new Set(["queued", "running", "building"]);

export function deployPhaseText(deploy: Deploy | null | undefined): string {
  if (!deploy) return "Not deployed";
  const kind = deploy.source === "promote" ? "Promotion" : deploy.source === "rollback" ? "Rollback" : "";
  if (deploy.status === "queued") return "Queued";
  if (ACTIVE_STATUSES.has(deploy.status)) return kind ? `${kind} running` : "Deploying";
  if (deploy.status === "success") return kind ? `${kind} complete` : "Succeeded";
  if (deploy.status === "failed" || deploy.status === "error") return kind ? `${kind} failed` : "Failed";
  return deploy.status.charAt(0).toUpperCase() + deploy.status.slice(1);
}

export function operationLabel(source: string | undefined): string {
  if (source === "promote") return "Promotion";
  if (source === "rollback") return "Rollback";
  if (source === "git") return "Git deploy";
  if (source === "sync") return "Sync deploy";
  if (source === "workspace") return "Workspace deploy";
  return "Deploy";
}

// ── Environment/lane helpers ──────────────────────────────────────────────

export function hasSlotRollout(envInfo: EnvInfo | null | undefined): boolean {
  return Boolean(envInfo?.active_slot);
}

export function rolloutStrategy(envInfo: EnvInfo | null | undefined): string {
  if (!hasSlotRollout(envInfo)) return "Single target";
  if (envInfo?.traffic_mode === "session") return envInfo.standby_slot ? "Session drain" : "Session routing";
  return "Blue/green handoff";
}

export function oldTargetLabel(envInfo: EnvInfo | null | undefined): string {
  if (!hasSlotRollout(envInfo)) return "Not staged";
  return (envInfo as EnvInfo)?.standby_slot ? "Old version draining" : "Removed";
}

export function trafficModeLabel(value: string | undefined): string {
  if (value === "session") return "Rolling";
  return value === "canary" ? "Canary" : "Blue/green";
}

export function accessLabel(value: string | undefined): string {
  if (value === "relay-login") return "Relay login";
  if (value === "signed-link") return "Signed link";
  if (value === "ip-allowlist") return "IP allowlist";
  return "Public";
}

export function engineLabel(value: string | undefined): string {
  return value === "station" ? "Station" : "Docker";
}

// Human-readable label for a BuildPlan.Kind / AppState.buildpack_kind value
// (relayd/main.go). Kinds not listed here (custom-dockerfile, static, etc)
// fall back to a generic title-cased version of the raw kind.
const FRAMEWORK_LABELS: Record<string, string> = {
  "node-next-standalone": "Next.js",
  "node-next": "Next.js",
  nextjs: "Next.js",
  astro: "Astro",
  sveltekit: "SvelteKit",
  remix: "Remix",
  nuxt: "Nuxt",
  "node-vite": "Vite",
  "expo-web": "Expo",
  "sprint-ui": "Sprint UI",
  bun: "Bun",
  node: "Node",
  php: "PHP",
  go: "Go",
  dotnet: ".NET",
  python: "Python",
  django: "Django",
  fastapi: "FastAPI",
  flask: "Flask",
  ruby: "Ruby",
  rails: "Rails",
  java: "Java",
  rust: "Rust",
  "c-cpp": "C/C++",
  "wasm-static": "WASM",
  static: "Static",
  "custom-dockerfile": "Dockerfile",
};

export function frameworkLabel(kind: string | undefined): string {
  const value = (kind ?? "").trim();
  if (!value) return "";
  if (FRAMEWORK_LABELS[value]) return FRAMEWORK_LABELS[value];
  return value
    .split("-")
    .map((part) => (part ? part[0].toUpperCase() + part.slice(1) : part))
    .join(" ");
}

export function normalizeEngineValue(value: string | undefined): string {
  return value === "station" ? "station" : "docker";
}

// ── Routing modes ─────────────────────────────────────────────────────────

const DIRECT_MODES = new Set(["tcp", "udp", "tcp+udp", "turn", "worker"]);

/** Modes where Relay publishes a socket, or nothing, instead of an HTTP route. */
export function isDirectMode(mode: string | undefined): boolean {
  return DIRECT_MODES.has(mode ?? "");
}

export function modeLabel(mode: string | undefined): string {
  if (mode === "traefik") return "Static";
  if (mode === "" || mode === "off") return "Off";
  if (mode === "tcp+udp") return "TCP + UDP";
  if (mode === "worker") return "Worker";
  return isDirectMode(mode) ? mode!.toUpperCase() : "HTTP";
}

// ── Companion helpers ─────────────────────────────────────────────────────

export function prettyCompanionType(value: string | undefined): string {
  const kind = (value ?? "custom").toLowerCase();
  if (kind === "relaydb") return "RelayDB";
  if (kind === "postgres") return "Postgres";
  if (kind === "redis") return "Redis";
  if (kind === "mysql") return "MySQL";
  if (kind === "mongo") return "Mongo";
  if (kind === "worker") return "Worker";
  return "Custom";
}

export function defaultCompanionDraft(kind = "postgres"): CompanionConfig {
  const base: CompanionConfig = {
    name: "",
    type: kind,
    version: "",
    image: "",
    command: "",
    stopped: false,
    port: 0,
    host_port: 0,
    env: {},
    volumes: [],
    health: {
      test: "",
      interval_seconds: 0,
      timeout_seconds: 0,
      retries: 0,
      start_period_seconds: 0,
    },
  };
  if (kind === "relaydb")
    return { ...base, name: "db", version: "17", profile: "auto", port: 5432 };
  if (kind === "postgres")
    return { ...base, name: "db", version: "16", port: 5432 };
  if (kind === "redis")
    return { ...base, name: "cache", version: "7", port: 6379 };
  if (kind === "worker")
    return {
      ...base,
      name: "worker",
      image: "ghcr.io/your-org/worker:latest",
      command: "node worker.js",
    };
  return {
    ...base,
    name: "custom",
    type: "custom",
    image: "ghcr.io/your-org/service:latest",
  };
}

export function envToText(env: Record<string, string> | undefined): string {
  return Object.entries(env ?? {})
    .map(([key, value]) => `${key}=${value}`)
    .join("\n");
}

export function textToEnv(text: string): Record<string, string> {
  return text
    .split(/\r?\n/)
    .map((line) => line.trim())
    .filter(Boolean)
    .reduce<Record<string, string>>((acc, line) => {
      const idx = line.indexOf("=");
      if (idx <= 0) return acc;
      acc[line.slice(0, idx).trim()] = line.slice(idx + 1).trim();
      return acc;
    }, {});
}

// ── Project normalization ─────────────────────────────────────────────────

// ── Log helpers ───────────────────────────────────────────────────────────

export function logLineTone(line: string): string {
  const lower = (line ?? "").toLowerCase();
  if (!lower) return "muted";
  if (
    lower.includes("error") ||
    lower.includes("failed") ||
    lower.includes("panic") ||
    lower.includes("fatal")
  )
    return "danger";
  if (lower.includes("warn")) return "warn";
  if (
    lower.includes("ready") ||
    lower.includes("done") ||
    lower.includes("complete") ||
    lower.includes("success")
  )
    return "ok";
  return "neutral";
}

export function buildLogStats(lines: string[]) {
  return lines.reduce(
    (acc, line) => {
      acc.total += 1;
      const tone = logLineTone(line);
      if (tone === "danger") acc.errors += 1;
      if (tone === "warn") acc.warnings += 1;
      if (tone === "ok") acc.success += 1;
      return acc;
    },
    { total: 0, errors: 0, warnings: 0, success: 0 },
  );
}

export function runtimeLogLevel(line: string): string {
  const lower = (line ?? "").toLowerCase();
  if (lower.includes("fatal") || lower.includes("panic")) return "fatal";
  if (lower.includes("error") || lower.includes("failed")) return "error";
  if (lower.includes("warn")) return "warn";
  if (lower.includes("debug") || lower.includes("trace")) return "debug";
  return "info";
}

export interface RuntimeLogEntry {
  raw: string;
  timestamp: string;
  time: string;
  message: string;
  level: string;
  host: string;
  request: string;
}

export function parseRuntimeLogEntry(
  raw: string,
  targetLabel: string,
): RuntimeLogEntry {
  const match = String(raw ?? "").match(/^(\d{4}-\d{2}-\d{2}T[^\s]+)\s(.*)$/);
  const timestamp = match?.[1] ?? "";
  const message = match?.[2] ?? String(raw ?? "");
  const level = runtimeLogLevel(message);
  return {
    raw: String(raw ?? ""),
    timestamp,
    time: timestamp
      ? formatDateTime(timestamp)
      : formatDateTime(new Date().toISOString()),
    message,
    level,
    host: targetLabel ?? "runtime",
    request: targetLabel ?? "runtime",
  };
}

export function sinceISO(windowFilter: string): string {
  const map: Record<string, number> = {
    "30m": 30 * 60 * 1000,
    "1h": 60 * 60 * 1000,
    "6h": 6 * 60 * 60 * 1000,
    "24h": 24 * 60 * 60 * 1000,
    "7d": 7 * 24 * 60 * 60 * 1000,
  };
  if (windowFilter === "all") return "";
  return new Date(Date.now() - (map[windowFilter] ?? map["1h"])).toISOString();
}

export function runtimeFilterMatches(
  entry: RuntimeLogEntry,
  levelFilter: string,
  query: string,
): boolean {
  const normalizedLevel = String(levelFilter ?? "").trim().toLowerCase();
  const entryLevel = String(entry.level ?? "").trim().toLowerCase();
  const matchesLevel =
    !normalizedLevel ||
    normalizedLevel === "all" ||
    (normalizedLevel === "warn" && (entryLevel === "warn" || entryLevel === "warning")) ||
    (normalizedLevel === "warning" && (entryLevel === "warn" || entryLevel === "warning")) ||
    (normalizedLevel === "error" && (entryLevel === "error" || entryLevel === "fatal")) ||
    (normalizedLevel === "fatal" && entryLevel === "fatal") ||
    (normalizedLevel === "info" && entryLevel === "info") ||
    (normalizedLevel === "debug" && (entryLevel === "debug" || entryLevel === "trace")) ||
    (normalizedLevel === "trace" && entryLevel === "trace");
  if (!matchesLevel) return false;
  const normalizedQuery = query.trim().toLowerCase();
  if (!normalizedQuery) return true;
  return [entry.message, entry.host, entry.request, entry.level]
    .filter(Boolean)
    .some((value) => String(value).toLowerCase().includes(normalizedQuery));
}

// ── Runtime lane state ────────────────────────────────────────────────────

export interface RuntimeLaneState {
  appStopped: boolean;
  appRunning: boolean;
  hasRunningTarget: boolean;
  activeSlot: string;
  standbySlot: string;
  offlineReason: string;
}

export const EMPTY_RUNTIME_LANE_STATE: RuntimeLaneState = Object.freeze({
  appStopped: false,
  appRunning: false,
  hasRunningTarget: false,
  activeSlot: "",
  standbySlot: "",
  offlineReason: "",
});

export function normalizeRuntimeLaneState(
  lane:
    | {
        app_stopped?: boolean;
        app_running?: boolean;
        has_running_target?: boolean;
        active_slot?: string;
        standby_slot?: string;
        offline_reason?: string;
      }
    | null
    | undefined,
  selectedEnv: EnvInfo | null | undefined,
): RuntimeLaneState {
  return {
    appStopped: Boolean(lane?.app_stopped ?? selectedEnv?.stopped),
    appRunning: Boolean(lane?.app_running),
    hasRunningTarget: Boolean(lane?.has_running_target),
    activeSlot: lane?.active_slot ?? "",
    standbySlot: lane?.standby_slot ?? "",
    offlineReason:
      lane?.offline_reason ??
      (selectedEnv?.stopped
        ? "This app lane is currently off. Start or redeploy it to resume runtime logs."
        : ""),
  };
}

export function isRuntimeOfflineError(
  message: string,
  laneState: RuntimeLaneState,
): boolean {
  const normalized = String(message ?? "")
    .trim()
    .toLowerCase();
  if (!normalized) return Boolean(laneState?.appStopped);
  return (
    Boolean(laneState?.appStopped) ||
    normalized.includes("no such container") ||
    normalized.includes("currently off") ||
    normalized.includes("offline")
  );
}

export function humanizeRuntimeStreamError(
  message: string,
  laneState: RuntimeLaneState,
  targetMeta: { label?: string } | null | undefined,
): string {
  const raw = String(message ?? "").trim();
  if (!raw) return laneState?.offlineReason ?? "";
  if (
    /no such container/i.test(raw) ||
    (/exit status 1/i.test(raw) && laneState?.offlineReason)
  ) {
    return (
      laneState?.offlineReason ||
      `${targetMeta?.label ?? "Selected runtime target"} is offline right now.`
    );
  }
  return raw;
}

// ── Stats helpers ─────────────────────────────────────────────────────────

export interface ProjectStats {
  total: number;
  successful: number;
  successes: number;
  failures: number;
  successRate: number;
  avgDuration: number;
  active: number;
  blueGreenContexts: number;
}

export function computeProjectStats(deploys: Deploy[]): ProjectStats {
  const total = deploys.length;
  const successful = deploys.filter((d) => d.status === "success").length;
  const failures = deploys.filter(
    (d) => d.status === "failed" || d.status === "error",
  ).length;
  const successRate = total ? (successful / total) * 100 : 0;
  const durations = deploys.map(deployDurationMs).filter(Boolean);
  const avgDuration = durations.length
    ? Math.round(durations.reduce((s, v) => s + v, 0) / durations.length)
    : 0;
  const active = deploys.filter((d) => ACTIVE_STATUSES.has(d.status)).length;
  return {
    total,
    successful,
    successes: successful,
    failures,
    successRate,
    avgDuration,
    active,
    blueGreenContexts: 0,
  };
}

// ── Numbers and lanes ─────────────────────────────────────────────────────

export function formatBytes(value: number): string {
  if (!Number.isFinite(value) || value <= 0) return "0 B";
  const units = ["B", "KB", "MB", "GB", "TB"];
  let unit = 0;
  while (value >= 1024 && unit < units.length - 1) {
    value /= 1024;
    unit += 1;
  }
  return `${unit === 0 || value >= 100 ? Math.round(value) : value.toFixed(1)} ${units[unit]}`;
}

export function compactNumber(n: number): string {
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(1)}M`;
  if (n >= 10_000) return `${Math.round(n / 1000)}k`;
  return (n ?? 0).toLocaleString();
}

export function formatRate(value: number): string {
  if (!Number.isFinite(value)) return "0%";
  return `${value.toFixed(value >= 10 ? 0 : 1)}%`;
}

export function ago(input: string | number | null | undefined): string {
  if (!input) return "–";
  const text = timeAgo(typeof input === "number" ? new Date(input).toISOString() : input);
  return text === "0s" ? "just now" : `${text} ago`;
}

export function plural(n: number, one: string, many = `${one}s`): string {
  return `${n.toLocaleString()} ${n === 1 ? one : many}`;
}

export function laneName(lane: { env: string; branch: string }): string {
  return `${lane.env}/${lane.branch}`;
}

export function deployName(deploy: Deploy): string {
  return deploy.build_number ? `#${deploy.build_number}` : deploy.id.slice(0, 8);
}

/** Time left on a dev or preview lane. `at` is unix milliseconds. */
export function expiryLabel(at: number | undefined, now = Date.now()): { label: string; urgent: boolean } | null {
  if (!at || at <= 0) return null;
  const minutes = Math.floor((at - now) / 60000);
  if (minutes < 0) return { label: "Expired", urgent: true };
  if (minutes < 60) return { label: `${minutes}m left`, urgent: true };
  const hours = Math.floor(minutes / 60);
  if (hours < 48) return { label: `${hours}h ${minutes % 60}m left`, urgent: hours < 2 };
  return { label: `${Math.floor(hours / 24)}d left`, urgent: false };
}

const ANSI = /\u001b\[[0-9;?]*[ -/]*[@-~]/g;

export function stripAnsi(line: string): string {
  return line.includes("\u001b") ? line.replace(ANSI, "") : line;
}
