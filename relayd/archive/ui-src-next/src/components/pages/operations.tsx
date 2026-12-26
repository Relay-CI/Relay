"use client";

import { useEffect, useMemo, useState } from "react";
import { cn } from "@/lib/utils";
import {
  getAdminOps,
  type AdminOpsApp,
  type AdminOpsContainerUsage,
  type AdminOpsDaemon,
  type AdminOpsDeployDelta,
  type AdminOpsLane,
  type AdminOpsMemSample,
  type AdminOpsResponse,
} from "@/lib/api";

function formatBytes(value: number): string {
  if (!Number.isFinite(value) || value <= 0) return "0 B";
  const units = ["B", "KB", "MB", "GB", "TB"];
  let size = value;
  let unit = 0;
  while (size >= 1024 && unit < units.length - 1) {
    size /= 1024;
    unit += 1;
  }
  return `${size >= 10 || unit === 0 ? size.toFixed(unit === 0 ? 0 : 1) : size.toFixed(2)} ${units[unit]}`;
}

function formatRate(value: number): string {
  if (!Number.isFinite(value)) return "0%";
  return `${value.toFixed(value >= 10 ? 0 : 1)}%`;
}

function formatSignedDelta(value: number, suffix: string): string {
  const sign = value > 0 ? "+" : value < 0 ? "-" : "";
  const abs = Math.abs(value);
  return `${sign}${abs.toFixed(abs >= 10 ? 0 : 1)}${suffix}`;
}

function formatDurationDelta(ms: number): string {
  const abs = Math.abs(ms);
  const seconds = abs / 1000;
  const body =
    seconds < 60
      ? `${seconds.toFixed(seconds >= 10 ? 0 : 1)}s`
      : `${(seconds / 60).toFixed(1)}m`;
  return `${ms > 0 ? "+" : ms < 0 ? "-" : ""}${body}`;
}

function formatDuration(ms: number): string {
  const abs = Math.max(0, ms);
  const seconds = abs / 1000;
  if (seconds < 60) return `${seconds.toFixed(seconds >= 10 ? 0 : 1)}s`;
  return `${(seconds / 60).toFixed(1)}m`;
}

function relativeTime(input?: string): string {
  if (!input) return "n/a";
  const ts = new Date(input).getTime();
  if (!Number.isFinite(ts)) return "n/a";
  const delta = Math.max(0, Date.now() - ts);
  const mins = Math.floor(delta / 60000);
  if (mins < 1) return "just now";
  if (mins < 60) return `${mins}m ago`;
  const hours = Math.floor(mins / 60);
  if (hours < 24) return `${hours}h ago`;
  return `${Math.floor(hours / 24)}d ago`;
}

function laneLabel(lane: AdminOpsLane): string {
  return lane.branch === "main" ? lane.env : `${lane.env}/${lane.branch}`;
}

function deltaTone(value: number, betterWhenLower = false): string {
  if (value === 0) return "text-white/45";
  const improved = betterWhenLower ? value < 0 : value > 0;
  return improved ? "text-emerald-300" : "text-amber-300";
}

function barWidth(percent: number, fallbackValue: number, cap = 100): string {
  if (percent > 0) return `${Math.max(4, Math.min(cap, percent))}%`;
  if (fallbackValue > 0) return `${Math.max(8, Math.min(cap, fallbackValue))}%`;
  return "0%";
}

type Sample = { at: number; cpu: number; memory: number };

function alerts(lane: AdminOpsLane) {
  if (lane.stopped) return [];
  const warnings: string[] = [];
  if (lane.current_image && !lane.usage.targets.some(t => t.running && t.id === "live"))
    warnings.push("Live process missing");
  else if (lane.usage.running_containers && !lane.usage.measured)
    warnings.push("Metrics unavailable");
  for (const t of lane.usage.targets) {
    if (t.station?.oom_kills)
      warnings.push(t.label + " · out-of-memory kills " + t.station.oom_kills);
    if (t.running && t.mem_limit_bytes > 0 && t.mem_percent >= 85)
      warnings.push(t.label + " at " + formatRate(t.mem_percent) + " memory");
  }
  if (lane.live?.requests && lane.live.server_error_rate >= 1)
    warnings.push(formatRate(lane.live.server_error_rate) + " server errors");
  return warnings;
}

function ResourceTrace({ samples, metric }: { samples: Sample[]; metric: "cpu" | "memory" }) {
  const values = samples.map(s => s[metric]);
  const peak = Math.max(0,...values);
  const cpu = metric === "cpu";
  const format = cpu ? formatRate : formatBytes;
  const label = cpu ? "CPU" : "Memory";
  const points = values.map((v,i) => [i * 600 / Math.max(1,values.length-1), 66 - v * 60 / (peak || 1)]);
  return (
    <figure className="min-w-0 px-5 py-4">
      <figcaption className="flex justify-between gap-2 text-xs text-white/65">
        <span>{label} · last {samples.length} samples</span>
        <span className="font-mono tabular-nums">{samples.length ? "Peak " + format(peak) : "No data"}</span>
      </figcaption>
      {values.length < 2 ? <p className="pt-6 h-20 text-xs text-white/50">Waiting for measurements…</p> :
        <svg role="img" aria-label={label + " trend, newest at right"} viewBox="0 0 600 72" preserveAspectRatio="none" className={cn("mt-2 h-20 w-full", cpu ? "text-emerald-300" : "text-sky-300")}>
          <path d="M0 6H600 M0 36H600 M0 66H600" stroke="currentColor" opacity=".14" strokeDasharray="3 5" />
          <polyline fill="none" stroke="currentColor" strokeWidth="2" vectorEffect="non-scaling-stroke" points={points.join(" ")} />
          {points.map(([x,y],i) => <circle key={samples[i].at} cx={x} cy={y} r="3" fill="currentColor"><title>{new Date(samples[i].at).toLocaleTimeString() + " · " + format(values[i])}</title></circle>)}
        </svg>}
    </figure>
  );
}

const REFRESH_MS = 10_000;

export function OperationsPage() {
  const [data, setData] = useState<AdminOpsResponse | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");
  const [samples,setSamples] = useState<Sample[]>([]);
  const [query,setQuery] = useState("");
  const [issuesOnly,setIssuesOnly] = useState(false);
  const [paused, setPaused] = useState(false);
  const [now, setNow] = useState(() => Date.now());

  // Poll while the tab is visible so the page reflects what's running now,
  // not what was running when it was opened. Refreshes keep the last good
  // snapshot on screen instead of flashing a loading state.
  useEffect(() => {
    if (paused) return;
    let cancelled = false;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const load = () => {
      if (document.visibilityState === "hidden") {
        timer = setTimeout(load, REFRESH_MS);
        return;
      }
      getAdminOps()
        .then((result) => {
          if (cancelled) return;
          setData(result);
          if (result.apps.some(app => app.usage.measured)) {
            const sample = { at: result.generated_at, cpu: result.summary.cpu_percent, memory: result.summary.mem_usage_bytes };
            setSamples(old => {
              const last = old.at(-1);
              if (last && sample.at === last.at) return old;
              return last && sample.at - last.at > 3 * REFRESH_MS ? [sample] : [...old.slice(-29), sample];
            });
          } else setSamples([]);
          setError("");
        })
        .catch((err) => {
          if (cancelled) return;
          setError(err instanceof Error ? err.message : "Failed to load operations data");
        })
        .finally(() => {
          if (cancelled) return;
          setLoading(false);
          timer = setTimeout(load, REFRESH_MS);
        });
    };
    load();
    return () => {
      cancelled = true;
      if (timer) clearTimeout(timer);
    };
  }, [paused]);

  useEffect(() => {
    const tick = setInterval(() => setNow(Date.now()), 1000);
    return () => clearInterval(tick);
  }, []);
  const updatedAgo = data ? Math.max(0, Math.round((now - data.generated_at) / 1000)) : 0;

  const issues = data?.apps.flatMap(app => app.lanes).filter(lane => alerts(lane).length).length ?? 0;
  const visible = useMemo(() => {
    const search = query.trim().toLowerCase();
    return (data?.apps ?? []).map(app => ({
      ...app,
      lanes: app.lanes.filter(lane => (!issuesOnly || alerts(lane).length > 0) &&
        [app.app,lane.env,lane.branch,lane.public_host,lane.engine].join(" ").toLowerCase().includes(search))
    })).filter(app => app.lanes.length)
      .sort((a,b) => b.usage.cpu_percent - a.usage.cpu_percent);
  }, [data, issuesOnly, query]);

  return (
    <div className="space-y-5">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <div className="eyebrow mb-0.5">Administration</div>
          <h1 className="text-xl font-semibold text-white">Operations</h1>
          <p className="text-sm text-white/40 mt-1">
            Track CPU and memory, then compare traffic and errors before and after each deploy.
          </p>
        </div>
        {data && (
          <div className="flex items-center gap-2 text-xs text-white/45">
            <span className={cn("w-1.5 h-1.5 rounded-full", error ? "bg-amber-400" : paused ? "bg-relay-muted" : "bg-emerald-400 motion-safe:animate-pulse")} />
            <span>{paused ? "Paused" : `Updated ${updatedAgo}s ago`}</span>
            <button
              type="button"
              onClick={() => setPaused((p) => !p)}
              className="rounded border border-white/[0.1] px-2 py-1 text-white/60 hover:text-white hover:border-white/25 transition-colors"
            >
              {paused ? "Resume" : "Pause"}
            </button>
          </div>
        )}
      </div>

      {loading && <div className="text-sm text-white/30 py-8 text-center">Loading operations telemetry…</div>}
      {error && (
        <div className="rounded-xl border border-red-500/25 bg-red-500/10 px-4 py-3 text-sm text-red-300">
          {error}{data ? " — showing the last successful snapshot." : ""}
        </div>
      )}

      {!loading && data && (
        <>
          <div className="grid grid-cols-2 lg:grid-cols-4 gap-3">
            <SummaryCard label="Live CPU" value={samples.length ? formatRate(data.summary.cpu_percent) : "—"} meta="sum of measured workloads" />
            <SummaryCard label="Live Memory" value={samples.length ? formatBytes(data.summary.mem_usage_bytes) : "—"} meta="measured processes" />
            <SummaryCard label="Runtime Storage" value={formatBytes(data.summary.storage_bytes)} meta="Docker filesystem layers" />
            <SummaryCard label="Online Lanes" value={String(data.summary.online_lanes)} meta={`${data.summary.lane_count - data.summary.online_lanes} offline · ${data.summary.app_count} ${data.summary.app_count === 1 ? "app" : "apps"}`} />
          </div>

          <div className="grid md:grid-cols-2 divide-y md:divide-y-0 md:divide-x divide-white/10 border border-white/10 rounded-xl">
            <ResourceTrace samples={samples} metric="cpu" />
            <ResourceTrace samples={samples} metric="memory" />
          </div>
          {data.station && (
            <section aria-label="Station daemon" className="rounded-xl border border-white/10 p-4 space-y-3">
              <div className="flex flex-wrap items-center gap-2">
                <h2 className="text-sm font-semibold text-white">Station daemon</h2>
                <span className={data.station.online ? "text-xs text-emerald-300" : "text-xs text-amber-300"}>
                  {data.station.online ? "Responding" : "Stats unavailable"}
                </span>
                <span className="text-xs text-white/65 break-all">{data.station.version}</span>
              </div>
              {data.station.online ? (
                <div className="grid grid-cols-1 sm:grid-cols-3 gap-2">
                  <MiniMetric label="Supervised" value={String(data.station.supervised)} sub="all Station workloads" />
                  <MiniMetric label="Resident memory" value={data.station.rss_bytes ? formatBytes(data.station.rss_bytes) : "—"} sub="daemon process only" />
                  <MiniMetric label="Uptime" value={formatDuration(data.station.uptime_seconds * 1000)} sub="since daemon start" />
                </div>
              ) : <p className="text-xs text-white/70">Check the Station socket or WSL connection and daemon version. Workloads can continue running while stats are unavailable.</p>}
              {data.station.storage_warning && (
                <p role="alert" className="rounded-lg border border-amber-300/40 bg-amber-300/10 px-3 py-2 text-xs text-amber-200">{data.station.storage_warning}</p>
              )}
            </section>
          )}
          {data.daemon && <DaemonPanel daemon={data.daemon} />}
          <div className="flex flex-wrap gap-3 items-center">
            <input type="search" aria-label="Filter apps and lanes" placeholder="Find app, branch, host or engine" value={query} onChange={e => setQuery(e.target.value)}
              className="flex-1 min-w-0 basis-64 rounded-lg border border-white/15 bg-transparent px-3 py-2 text-sm text-white focus-visible:outline-sky-300" />
            <button type="button" aria-pressed={issuesOnly} onClick={() => setIssuesOnly(v => !v)}
              className={cn("rounded-lg border px-3 py-2 text-sm focus-visible:outline-sky-300",issuesOnly ? "border-amber-300 bg-amber-300/10 text-amber-200" : "border-white/15 text-white/75")}>
              Needs attention · {issues}
            </button>
          </div>
          <div className="space-y-4">
            {!visible.length && <p className="text-sm text-white/60">No lanes match these filters.</p>}
            {visible.map((app) => (
              <AppSection key={app.app} app={app} />
            ))}
          </div>
        </>
      )}
    </div>
  );
}

function SummaryCard({ label, value, meta }: { label: string; value: string; meta: string }) {
  return (
    <div className="rounded-xl border border-white/[0.06] bg-white/[0.02] px-4 py-4">
      <div className="eyebrow mb-1">{label}</div>
      <div className="text-2xl font-semibold text-white">{value}</div>
      <div className="text-xs text-white/38 mt-1">{meta}</div>
    </div>
  );
}

function MemorySparkline({ samples }: { samples: AdminOpsMemSample[] }) {
  if (samples.length < 2) {
    return <div className="text-xs text-white/30">Collecting samples…</div>;
  }
  const w = 240;
  const h = 48;
  const values = samples.map((s) => (s.rss_bytes > 0 ? s.rss_bytes : s.heap_bytes));
  const max = Math.max(...values, 1);
  const points = values
    .map((v, i) => `${((i / (values.length - 1)) * w).toFixed(1)},${(h - 2 - (v / max) * (h - 6)).toFixed(1)}`)
    .join(" ");
  return (
    <svg width={w} height={h} viewBox={`0 0 ${w} ${h}`} className="block" aria-label="Daemon memory, last hour">
      <polyline points={points} fill="none" stroke="rgba(0,188,212,0.85)" strokeWidth="1.5" />
    </svg>
  );
}

function DaemonPanel({ daemon }: { daemon: AdminOpsDaemon }) {
  return (
    <div className="rounded-2xl border border-white/[0.08] bg-white/[0.02] p-5">
      <div className="flex items-center justify-between gap-3 mb-4">
        <div>
          <div className="eyebrow mb-0.5">Relay daemon</div>
          <div className="text-base font-semibold text-white">relayd memory footprint</div>
        </div>
        <div className="text-right">
          <MemorySparkline samples={daemon.samples} />
          <div className="text-[10px] text-white/35 mt-1">RSS, last hour</div>
        </div>
      </div>
      <div className="grid grid-cols-2 md:grid-cols-3 xl:grid-cols-6 gap-3">
        <MiniMetric label="RSS" value={daemon.rss_bytes > 0 ? formatBytes(daemon.rss_bytes) : "n/a"} sub="resident memory" />
        <MiniMetric label="Go heap" value={formatBytes(daemon.heap_alloc_bytes)} sub={`${formatBytes(daemon.heap_sys_bytes)} reserved`} />
        <MiniMetric
          label="Memory limit"
          value={daemon.go_mem_limit_bytes ? formatBytes(daemon.go_mem_limit_bytes) : "none"}
          sub="GC soft limit"
        />
        <MiniMetric label="Goroutines" value={String(daemon.goroutines)} sub="concurrent tasks" />
        <MiniMetric
          label="Host RAM"
          value={daemon.host_mem_total_mb ? formatBytes(daemon.host_mem_total_mb * 1024 * 1024) : "unknown"}
          sub="physical memory"
        />
        <MiniMetric
          label="Swap"
          value={daemon.host_swap_mb > 0 ? formatBytes(daemon.host_swap_mb * 1024 * 1024) : "none"}
          sub={daemon.host_swap_mb > 0 ? "configured" : "consider adding swap"}
        />
      </div>
    </div>
  );
}

function AppSection({ app }: { app: AdminOpsApp }) {
  return (
    <section className="rounded-2xl border border-white/[0.06] bg-white/[0.02] overflow-hidden">
      <div className="px-5 py-4 border-b border-white/[0.06] bg-[linear-gradient(90deg,rgba(255,255,255,0.04),rgba(0,188,212,0.05),transparent)]">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div>
            <div className="text-base font-semibold text-white">{app.app}</div>
            <div className="text-xs text-white/40">
              {app.online_lanes}/{app.lane_count} lanes online
            </div>
          </div>
          <div className="flex flex-wrap gap-2 text-xs">
            <Badge label={`CPU ${app.usage.measured ? formatRate(app.usage.cpu_percent) : "—"}`} />
            <Badge label={`MEM ${app.usage.measured ? formatBytes(app.usage.mem_usage_bytes) : "—"}`} />
            <Badge label={`STORAGE ${app.lanes.every(l => l.engine === "station") ? "—" : formatBytes(app.usage.storage_bytes)}`} />
          </div>
        </div>
      </div>
      <div className="grid grid-cols-1 2xl:grid-cols-2 gap-4 p-4">
        {app.lanes.map((lane) => (
          <LaneCard key={`${lane.app}-${lane.env}-${lane.branch}`} lane={lane} />
        ))}
      </div>
    </section>
  );
}

function LaneCard({ lane }: { lane: AdminOpsLane }) {
  return (
    <div className="rounded-xl border border-white/[0.08] bg-white/[0.02] p-4 space-y-4">
      <div className="flex items-start justify-between gap-3">
        <div>
          <div className="flex items-center gap-2">
            <div className="text-sm font-semibold text-white">{laneLabel(lane)}</div>
            <span
              className={cn(
                "text-[10px] px-1.5 py-0.5 rounded border",
                lane.stopped || lane.usage.running_containers === 0
                  ? "border-white/[0.08] text-white/35 bg-white/[0.04]"
                  : "border-emerald-500/20 text-emerald-300 bg-emerald-500/10",
              )}
            >
              {lane.stopped || lane.usage.running_containers === 0 ? "offline" : "live"}
            </span>
            {(lane.replicas ?? 1) > 1 && (
              <span className="text-[10px] px-1.5 py-0.5 rounded border border-sky-500/20 text-sky-300 bg-sky-500/10">
                ×{lane.replicas} replicas
              </span>
            )}
            {!!lane.variants && (
              <span className="text-[10px] px-1.5 py-0.5 rounded border border-violet-500/20 text-violet-300 bg-violet-500/10">
                {lane.variants} variant{lane.variants === 1 ? "" : "s"}
              </span>
            )}
          </div>
          <div className="text-xs text-white/40 mt-1">
            {lane.engine} {lane.public_host ? `· ${lane.public_host}` : lane.host_port ? `· port ${lane.host_port}` : ""}
          </div>
        </div>
        <div className="text-right">
          <div className="text-lg font-semibold text-white">{lane.usage.measured ? formatRate(lane.usage.cpu_percent) : "—"}</div>
          <div className="text-[10px] text-white/35">CPU now</div>
        </div>
      </div>

      {alerts(lane).map(message => <p key={message} className="text-xs text-amber-300">{message}</p>)}
      <div className="grid grid-cols-3 gap-2">
        <MiniMetric label="Memory" value={lane.usage.measured ? formatBytes(lane.usage.mem_usage_bytes) : "—"} sub={lane.usage.mem_limit_bytes > 0 ? formatRate(lane.usage.mem_percent) : lane.engine === "station" ? "limit unavailable" : "no cap"} />
        <MiniMetric label="Storage" value={lane.engine === "station" ? "—" : formatBytes(lane.usage.storage_bytes)} sub={`${lane.usage.container_count} containers`} />
        <MiniMetric label="Network" value={lane.engine === "station" ? "—" : formatBytes(lane.usage.net_rx_bytes + lane.usage.net_tx_bytes)} sub="rx + tx" />
      </div>

      {lane.live && (
        <div className="grid grid-cols-3 gap-2">
          <MiniMetric
            label="Traffic (15m)"
            value={lane.live.requests ? `${lane.live.requests_per_min.toFixed(lane.live.requests_per_min >= 10 ? 0 : 1)}/min` : "idle"}
            sub={`${lane.live.requests.toLocaleString()} requests`}
          />
          <MiniMetric
            label="5xx (15m)"
            value={lane.live.requests ? formatRate(lane.live.server_error_rate) : "—"}
            sub={!lane.live.requests ? "no requests" : lane.live.server_error_rate >= 1 ? "investigate" : "healthy"}
          />
          <MiniMetric label="p95 latency" value={lane.live.p95_ms ? `${lane.live.p95_ms} ms` : "—"} sub="pages + API" />
        </div>
      )}

      {lane.engine === "station" && (
        <div className="text-xs text-white/70 break-all space-y-1">
          <p>Current image · {lane.current_image || "None recorded"}</p>
          <p>Previous image · {lane.previous_image || "None recorded"}</p>
          {lane.usage.targets.some(t => t.id === "standby" && t.running) && <p>Standby process running</p>}
        </div>
      )}
      {lane.latest && <DeployDeltaPanel delta={lane.latest} />}

      <div className="space-y-2">
        <div className="eyebrow">Container breakdown</div>
        {lane.usage.note && (
          <div className="text-xs text-white/35">{lane.usage.note}</div>
        )}
        <div className="space-y-2">
          {lane.usage.targets.map((target) => (
            <ContainerRow key={target.id} target={target} station={lane.engine === "station"} measured={target.measured ?? lane.usage.measured} />
          ))}
        </div>
      </div>
    </div>
  );
}

function DeployDeltaPanel({ delta }: { delta: AdminOpsDeployDelta }) {
  const buildTone = deltaTone(delta.build_duration_delta_ms ?? 0, true);
  const errTone = deltaTone(delta.server_error_rate_delta ?? 0, true);
  const reqTone = deltaTone(delta.request_delta ?? 0, false);

  return (
    <div className="rounded-xl border border-white/[0.08] bg-white/[0.03] p-3.5 space-y-3">
      <div className="flex items-start justify-between gap-3">
        <div>
          <div className="eyebrow mb-0.5">Latest deploy</div>
          <div className="text-sm font-semibold text-white">
            #{delta.current.build_number || "?"} · {relativeTime(delta.current.created_at)}
          </div>
        </div>
        <div className="text-right">
          <div className="text-xs text-white/35">Build duration</div>
          <div className="text-sm text-white">{formatDuration(delta.current.build_duration_ms ?? 0)}</div>
        </div>
      </div>

      {delta.previous ? (
        <div className="grid grid-cols-1 md:grid-cols-3 gap-2">
          <DeltaChip
            label="Build vs previous"
            value={formatDurationDelta(delta.build_duration_delta_ms ?? 0)}
            tone={buildTone}
            caption={delta.build_duration_delta_ms && delta.build_duration_delta_ms < 0 ? "faster" : "slower"}
          />
          <DeltaChip
            label="5xx rate delta"
            value={formatSignedDelta(delta.server_error_rate_delta ?? 0, " pts")}
            tone={errTone}
            caption={delta.analytics_available ? `window ${Math.round((delta.window.seconds || 0) / 60)}m` : "traffic unavailable"}
          />
          <DeltaChip
            label="Requests delta"
            value={`${delta.request_delta && delta.request_delta > 0 ? "+" : ""}${(delta.request_delta ?? 0).toLocaleString()}`}
            tone={reqTone}
            caption={delta.analytics_available ? "same post-deploy window" : "traffic unavailable"}
          />
        </div>
      ) : (
        <div className="text-xs text-white/35">{delta.analytics_note || "No prior successful deploy to compare yet."}</div>
      )}

      {delta.analytics_available && delta.current_traffic && delta.previous_traffic && (
        <div className="grid grid-cols-2 gap-2 text-xs">
          <TrafficBox title="Latest window" traffic={delta.current_traffic} />
          <TrafficBox title="Previous window" traffic={delta.previous_traffic} />
        </div>
      )}
      {!delta.analytics_available && delta.analytics_note && (
        <div className="text-xs text-white/35">{delta.analytics_note}</div>
      )}
    </div>
  );
}

function DeltaChip({
  label,
  value,
  tone,
  caption,
}: {
  label: string;
  value: string;
  tone: string;
  caption: string;
}) {
  return (
    <div className="rounded-lg border border-white/[0.06] bg-white/[0.02] px-3 py-2.5">
      <div className="text-[10px] text-white/35 mb-1">{label}</div>
      <div className={cn("text-sm font-semibold", tone)}>{value}</div>
      <div className="text-[10px] text-white/30 mt-1">{caption}</div>
    </div>
  );
}

function TrafficBox({
  title,
  traffic,
}: {
  title: string;
  traffic: NonNullable<AdminOpsDeployDelta["current_traffic"]>;
}) {
  return (
    <div className="rounded-lg border border-white/[0.06] bg-white/[0.02] px-3 py-2.5 space-y-1">
      <div className="text-[10px] text-white/35">{title}</div>
      <div className="text-xs text-white/70">Requests: {traffic.requests.toLocaleString()}</div>
      <div className="text-xs text-white/70">5xx rate: {formatRate(traffic.server_error_rate)}</div>
      <div className="text-xs text-white/70">Bandwidth: {formatBytes(traffic.bandwidth_bytes)}</div>
    </div>
  );
}

function ContainerRow({ target, station, measured }: { target: AdminOpsContainerUsage; station: boolean; measured: boolean }) {
  return (
    <div className="rounded-lg border border-white/[0.06] bg-white/[0.02] px-3 py-3">
      <div className="flex items-start justify-between gap-3">
        <div className="min-w-0">
          <div className="text-xs font-medium text-white truncate">{target.label}</div>
          <div className="text-[10px] text-white/35 truncate">{target.container}</div>
        </div>
        <span
          className={cn(
            "text-[10px] px-1.5 py-0.5 rounded",
            target.running
              ? "bg-emerald-500/10 text-emerald-300"
              : "bg-white/[0.04] text-white/35",
          )}
        >
          {target.running ? "running" : "idle"}
        </span>
      </div>
      {target.station && (
        <dl className="mt-3 flex flex-wrap gap-x-4 gap-y-1 text-xs text-white/70 tabular-nums">
          {[
            ["Restarts", target.station.restarts],
            ["Tasks", target.station.pids],
            ["OOM kills", target.station.oom_kills],
            ["CPU limit", target.station.cpus || "Unlimited"],
            ["Memory limit", target.mem_limit_bytes ? formatBytes(target.mem_limit_bytes) : "Unlimited"],
            ["Peak", target.station.peak_bytes ? formatBytes(target.station.peak_bytes) : "—"],
          ].map(([label, value]) => <div key={label} className="flex gap-1"><dt>{label}</dt><dd className="text-white">{value}</dd></div>)}
        </dl>
      )}
      <div className="grid grid-cols-3 gap-3 mt-3">
        <TinyBar label="CPU" value={target.running && measured ? formatRate(target.cpu_percent) : "—"} percent={target.cpu_percent} accent="bg-emerald-400/75" />
        <TinyBar label="MEM" value={target.running && measured ? formatBytes(target.mem_usage_bytes) : "—"} percent={target.mem_percent} accent="bg-sky-400/75" />
        <TinyBar label="STORAGE" value={station ? "—" : formatBytes(target.storage_bytes)} percent={0} accent="bg-amber-300/75" fallback={0} />
      </div>
    </div>
  );
}

function TinyBar({
  label,
  value,
  percent,
  accent,
  fallback = 0,
}: {
  label: string;
  value: string;
  percent: number;
  accent: string;
  fallback?: number;
}) {
  return (
    <div>
      <div className="flex items-center justify-between gap-2 text-[10px] text-white/40 mb-1">
        <span>{label}</span>
        <span>{value}</span>
      </div>
      <div className="h-1.5 rounded-full bg-white/[0.05] overflow-hidden">
        <div className={cn("h-full rounded-full", accent)} style={{ width: barWidth(percent, fallback) }} />
      </div>
    </div>
  );
}

function MiniMetric({
  label,
  value,
  sub,
}: {
  label: string;
  value: string;
  sub: string;
}) {
  return (
    <div className="rounded-lg border border-white/[0.06] bg-white/[0.03] px-3 py-2.5">
      <div className="text-[10px] text-white/35 mb-1">{label}</div>
      <div className="text-sm text-white">{value}</div>
      <div className="text-[10px] text-white/30 mt-1">{sub}</div>
    </div>
  );
}

function Badge({ label }: { label: string }) {
  return (
    <span className="rounded-full border border-white/[0.08] bg-white/[0.04] px-2.5 py-1 text-white/55">
      {label}
    </span>
  );
}
