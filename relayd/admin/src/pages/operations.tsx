import { useMemo, useState } from "preact/hooks";
import { Pause, Play, Search } from "lucide-preact";
import { getAdminOps, type AdminOpsApp, type AdminOpsContainerUsage, type AdminOpsDaemon, type AdminOpsDeployDelta, type AdminOpsLane, type AdminOpsResponse } from "../lib/api.ts";
import { ago, engineLabel, formatBytes, prettyDuration, formatRate, laneName, plural } from "../lib/format.ts";
import { prefetch, useQuery } from "../lib/query.ts";
import { Link } from "../lib/router.tsx";
import { projectPath } from "../lib/store.ts";
import { LineChart, Meter, Sparkline } from "../ui/charts.tsx";
import { Button, Code, Empty, Facts, Figures, Input, LoadError, Note, Page, Section, Skeleton, Status, useNow } from "../ui/kit.tsx";
import { OwnerOnly } from "../ui/owner-page.tsx";

const EVERY = 10_000;
export const warm = () => prefetch("server/ops", getAdminOps);
interface Sample {
  at: number;
  cpu: number;
  memory: number;
}

export function warningsOf(lane: AdminOpsLane): string[] {
  if (lane.stopped) return [];
  const out: string[] = [];
  if (lane.current_image && !lane.usage.targets.some((t) => t.running && t.id === "live")) out.push("The app is not running");
  else if (lane.usage.running_containers && !lane.usage.measured) out.push("No measurements");
  for (const t of lane.usage.targets) {
    if (t.station?.oom_kills) out.push(`${t.label} was killed ${t.station.oom_kills} times for lack of memory`);
    if (t.running && t.mem_limit_bytes > 0 && t.mem_percent >= 85) out.push(`${t.label} uses ${formatRate(t.mem_percent)} of its memory`);
  }
  if (lane.live?.requests && lane.live.server_error_rate >= 1) out.push(`${formatRate(lane.live.server_error_rate)} server errors`);
  return out;
}

// Kept outside the page, so the traces continue when you come back.
let samples: Sample[] = [];
function record(data: AdminOpsResponse) {
  if (!data.apps.some((a) => a.usage.measured)) {
    samples = [];
    return;
  }
  const last = samples.at(-1);
  if (last?.at === data.generated_at) return;
  const next = { at: data.generated_at, cpu: data.summary.cpu_percent, memory: data.summary.mem_usage_bytes };
  samples = last && next.at - last.at > 3 * EVERY ? [next] : [...samples.slice(-29), next];
}

export default function Operations() {
  return (
    <OwnerOnly title="Operations">
      <Live />
    </OwnerOnly>
  );
}

function Live() {
  const [paused, setPaused] = useState(false);
  const query = useQuery("server/ops", getAdminOps, { poll: paused ? undefined : EVERY });
  const [text, setText] = useState("");
  const [issuesOnly, setIssuesOnly] = useState(false);
  const data = query.data;
  if (data) record(data);
  const issues = data?.apps.flatMap((a) => a.lanes).filter((l) => warningsOf(l).length).length ?? 0;
  const visible = useMemo(() => {
    const q = text.trim().toLowerCase();
    return (data?.apps ?? [])
      .map((app) => ({ ...app, lanes: app.lanes.filter((l) => (!issuesOnly || warningsOf(l).length > 0) && [app.app, l.env, l.branch, l.public_host, l.engine].join(" ").toLowerCase().includes(q)) }))
      .filter((app) => app.lanes.length)
      .sort((a, b) => b.usage.cpu_percent - a.usage.cpu_percent);
  }, [data, text, issuesOnly]);
  const measured = samples.length > 0;
  const times = samples.map((s) => new Date(s.at).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", second: "2-digit" }));
  return (
    <Page
      title="Operations"
      wide
      intro="What every app on this server uses right now, and what each deployment changed."
      actions={
        data && (
          <>
            <Updated at={data.generated_at} paused={paused} />
            <Button icon={paused ? <Play size={14} /> : <Pause size={14} />} onClick={() => setPaused(!paused)}>
              {paused ? "Resume" : "Pause"}
            </Button>
          </>
        )
      }
    >
      {query.error && <LoadError what={data ? "new measurements" : "measurements"} error={query.error} retry={query.refresh} />}
      {query.loading && <Skeleton rows={8} />}
      {data && (
        <>
          <Figures
            items={[
              { label: "CPU", value: measured ? formatRate(data.summary.cpu_percent) : "–", note: "100% is one core" },
              { label: "Memory", value: measured ? formatBytes(data.summary.mem_usage_bytes) : "–", note: "of all apps" },
              { label: "Container storage", value: formatBytes(data.summary.storage_bytes), note: "without volumes" },
              { label: "Lanes online", value: `${data.summary.online_lanes} of ${data.summary.lane_count}`, note: `in ${plural(data.summary.app_count, "app")}` },
            ]}
          />
          {samples.length > 1 ? (
            <div class="columns">
              <Section title="CPU">
                <LineChart label="CPU of all apps" height={170} labels={times} series={[{ name: "CPU", values: samples.map((s) => s.cpu), color: "var(--relay-accent)" }]} format={formatRate} />
              </Section>
              <Section title="Memory">
                <LineChart label="Memory of all apps" height={170} labels={times} series={[{ name: "Memory", values: samples.map((s) => s.memory), color: "var(--relay-teal)" }]} format={formatBytes} />
              </Section>
            </div>
          ) : (
            <p class="quiet">{measured ? "The charts start with the next measurement, in a few seconds." : "No running app reports CPU or memory."}</p>
          )}
          <Section
            title="Apps"
            actions={
              <div class="filters">
                <span class="search">
                  <Search size={14} />
                  <Input type="search" aria-label="Find an app or lane" placeholder="App, branch or domain" value={text} onInput={setText} />
                </span>
                <Button aria-pressed={issuesOnly} disabled={!issues && !issuesOnly} onClick={() => setIssuesOnly(!issuesOnly)}>
                  {issues ? `${issues} ${issues === 1 ? "needs" : "need"} attention` : "Nothing needs attention"}
                </Button>
              </div>
            }
          >
            {!visible.length && (
              <Empty
                title={data.apps.length ? "No lane matches" : "No apps yet"}
                action={
                  data.apps.length ? (
                    <Button
                      onClick={() => {
                        setText("");
                        setIssuesOnly(false);
                      }}
                    >
                      Show all lanes
                    </Button>
                  ) : undefined
                }
              />
            )}
            {visible.map((app) => (
              <AppUsage key={app.app} app={app} />
            ))}
          </Section>
          {data.station && (
            <Section title="Station" actions={<Status tone={data.station.online ? "ok" : "warn"}>{data.station.online ? "Responding" : "No answer"}</Status>}>
              {data.station.online ? (
                <Facts
                  items={[
                    ["Version", data.station.version || "–"],
                    ["Processes it runs", String(data.station.supervised)],
                    ["Memory", data.station.rss_bytes ? formatBytes(data.station.rss_bytes) : "–"],
                    ["Running for", prettyDuration(data.station.uptime_seconds * 1000)],
                  ]}
                />
              ) : (
                <p class="quiet">Check the Station socket, the WSL connection and the daemon version. Apps can keep running while it does not answer.</p>
              )}
              {data.station.storage_warning && <Note tone="warn">{data.station.storage_warning}</Note>}
            </Section>
          )}
          {data.daemon && <Daemon daemon={data.daemon} />}
        </>
      )}
    </Page>
  );
}

function Updated({ at, paused }: { at: number; paused: boolean }) {
  const now = useNow(1000);
  return <span class="quiet num">{paused ? "Paused" : `Updated ${Math.max(0, Math.round((now - at) / 1000))} s ago`}</span>;
}

function Daemon({ daemon }: { daemon: AdminOpsDaemon }) {
  const values = daemon.samples.map((s) => s.rss_bytes || s.heap_bytes);
  return (
    <Section title="Relay itself">
      <div class="columns">
        <Facts
          items={[
            ["Memory", daemon.rss_bytes > 0 ? formatBytes(daemon.rss_bytes) : "–"],
            ["Go heap", `${formatBytes(daemon.heap_alloc_bytes)} of ${formatBytes(daemon.heap_sys_bytes)} reserved`],
            ["Memory limit", daemon.go_mem_limit_bytes ? formatBytes(daemon.go_mem_limit_bytes) : "None"],
            ["Goroutines", String(daemon.goroutines)],
            ["Server memory", daemon.host_mem_total_mb ? formatBytes(daemon.host_mem_total_mb * 1048576) : "Unknown"],
            ["Swap", daemon.host_swap_mb > 0 ? formatBytes(daemon.host_swap_mb * 1048576) : "None. Builds are safer with some."],
          ]}
        />
        {values.length > 1 ? (
          <figure>
            <Sparkline values={values} label={`Memory of Relay in the last hour, now ${formatBytes(values.at(-1)!)}`} />
            <figcaption class="quiet">
              Memory in the last hour, highest {formatBytes(Math.max(...values))}
            </figcaption>
          </figure>
        ) : (
          <p class="quiet">The memory chart needs a few minutes of data.</p>
        )}
      </div>
    </Section>
  );
}

function AppUsage({ app }: { app: AdminOpsApp }) {
  const station = app.lanes.every((l) => l.engine === "station");
  return (
    <section class="usage-app" aria-label={app.app}>
      <header>
        <h3>
          <Link to={projectPath(app.app, "", app.lanes[0])}>{app.app}</Link>
        </h3>
        <span class="quiet num">
          {app.online_lanes} of {app.lane_count} online
          {app.usage.measured && `, ${formatRate(app.usage.cpu_percent)} CPU, ${formatBytes(app.usage.mem_usage_bytes)} memory`}
          {!station && `, ${formatBytes(app.usage.storage_bytes)} storage`}
        </span>
      </header>
      {app.lanes.map((lane) => (
        <LaneUsage key={laneName(lane)} lane={lane} />
      ))}
    </section>
  );
}

function LaneUsage({ lane }: { lane: AdminOpsLane }) {
  const { usage, live } = lane;
  const [open, setOpen] = useState(false);
  const station = lane.engine === "station";
  const online = !lane.stopped && usage.running_containers > 0;
  const warnings = warningsOf(lane);
  const cell = (label: string, value: string, note?: string) => (
    <div>
      <dt>{label}</dt>
      <dd>{value}</dd>
      {note && <dd class="quiet">{note}</dd>}
    </div>
  );
  return (
    <details class="usage" open={open} onToggle={(e) => setOpen(e.currentTarget.open)}>
      <summary>
        <span class="usage-name">
          <span class="name">{laneName(lane)}</span>
          <span class="sub">
            {[engineLabel(lane.engine), lane.public_host || (lane.host_port ? `port ${lane.host_port}` : ""), (lane.replicas ?? 1) > 1 && `${lane.replicas} replicas`, lane.variants && plural(lane.variants, "variant")].filter(Boolean).join(", ")}
          </span>
        </span>
        <Status tone={warnings.length ? "warn" : online ? "ok" : "idle"}>{warnings[0] ? `${warnings[0]}${warnings.length > 1 ? ` and ${warnings.length - 1} more` : ""}` : online ? "Online" : "Offline"}</Status>
        <span class="usage-bar">
          <span class="num">{usage.measured ? formatRate(usage.cpu_percent) : "–"} CPU</span>
          <Meter percent={usage.cpu_percent} label="CPU" />
        </span>
        <span class="usage-bar">
          <span class="num">{usage.measured ? formatBytes(usage.mem_usage_bytes) : "–"}</span>
          <Meter percent={usage.mem_percent} label="Memory" tone={usage.mem_percent >= 85 ? "warn" : undefined} />
        </span>
      </summary>
      {open && (
        <div class="usage-more">
          {warnings.length > 1 && (
            <Note tone="warn">
              {warnings.map((w) => (
                <p key={w}>{w}</p>
              ))}
            </Note>
          )}
          <dl class="usage-cells">
            {live && cell("Requests, 15 min", live.requests ? `${live.requests_per_min.toFixed(live.requests_per_min >= 10 ? 0 : 1)} per min` : "None", live.requests ? `${live.requests.toLocaleString()} in total` : undefined)}
            {live && cell("Server errors", live.requests ? formatRate(live.server_error_rate) : "–")}
            {live && cell("Response time", live.p95_ms ? `${live.p95_ms} ms` : "–", live.p95_ms ? "95% are faster" : undefined)}
            {cell("Memory limit", usage.mem_limit_bytes > 0 ? `${formatRate(usage.mem_percent)} of ${formatBytes(usage.mem_limit_bytes)}` : station ? "Not reported" : "None")}
            {!station && cell("Storage", formatBytes(usage.storage_bytes), plural(usage.container_count, "container"))}
            {!station && cell("Network", formatBytes(usage.net_rx_bytes + usage.net_tx_bytes), "in and out")}
          </dl>
          {station && (
            <Facts
              items={[
                ["Current image", lane.current_image ? <Code>{lane.current_image}</Code> : "None"],
                ["Previous image", lane.previous_image ? <Code>{lane.previous_image}</Code> : "None"],
                ...(usage.targets.some((t) => t.id === "standby" && t.running) ? [["Standby", "Running"] as [string, string]] : []),
              ]}
            />
          )}
          {lane.latest && <Change delta={lane.latest} lane={lane} />}
          {usage.note && <p class="quiet">{usage.note}</p>}
          {usage.targets.length > 0 && (
            <div class="table-box">
              <table class="table stack-table">
                <thead>
                  <tr>
                    <th>{station ? "Process" : "Container"}</th>
                    <th>Status</th>
                    <th class="right">CPU</th>
                    <th class="right">Memory</th>
                    <th class="right">{station ? "Limits" : "Storage"}</th>
                  </tr>
                </thead>
                <tbody>
                  {usage.targets.map((t) => (
                    <Target key={t.id} t={t} station={station} measured={t.measured ?? usage.measured} />
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </div>
      )}
    </details>
  );
}

function Target({ t, station, measured }: { t: AdminOpsContainerUsage; station: boolean; measured: boolean }) {
  const shown = t.running && measured;
  return (
    <tr>
      <td>
        <span class="name">{t.label}</span>
        <span class="sub mono">{t.container}</span>
      </td>
      <td>
        <Status tone={t.running ? "ok" : "idle"}>{t.running ? "Running" : "Off"}</Status>
        {t.station && (
          <small>
            {plural(t.station.restarts, "restart")}, {plural(t.station.pids, "task")}, {plural(t.station.oom_kills, "memory kill")}
          </small>
        )}
      </td>
      <td class="right num" data-label="CPU">
        {shown ? formatRate(t.cpu_percent) : "–"}
      </td>
      <td class="right num" data-label="Memory">
        {shown ? formatBytes(t.mem_usage_bytes) : "–"}
        {t.station?.peak_bytes ? <small>Highest {formatBytes(t.station.peak_bytes)}</small> : null}
      </td>
      <td class="right num" data-label={station ? "Limits" : "Storage"}>
        {station ? `${t.station?.cpus || "No limit on"} CPU, ${t.mem_limit_bytes ? formatBytes(t.mem_limit_bytes) : "no limit on"} memory` : formatBytes(t.storage_bytes)}
      </td>
    </tr>
  );
}

function Change({ delta, lane }: { delta: AdminOpsDeployDelta; lane: AdminOpsLane }) {
  const { current, previous, current_traffic: now, previous_traffic: before } = delta;
  const build = delta.build_duration_delta_ms ?? 0;
  const errors = delta.server_error_rate_delta ?? 0;
  const requests = delta.request_delta ?? 0;
  const signed = (n: number, text: string) => (n > 0 ? `+${text}` : n < 0 ? `-${text}` : "No change");
  const tone = (n: number) => (n === 0 ? undefined : n > 0 ? "tone-warn" : "tone-ok");
  return (
    <div class="usage-change">
      <p>
        <Link to={projectPath(lane.app, `deployments/${current.id}`, lane)}>Deployment {current.build_number ? `#${current.build_number}` : ""}</Link>, {ago(current.created_at)}, built in {prettyDuration(current.build_duration_ms ?? 0)}
      </p>
      {previous ? (
        <table class="table">
          <thead>
            <tr>
              <th>Compared with #{previous.build_number || "?"}</th>
              <th class="right">Before</th>
              <th class="right">Now</th>
              <th class="right">Change</th>
            </tr>
          </thead>
          <tbody>
            <tr>
              <td>Build time</td>
              <td class="right num">{prettyDuration(previous.build_duration_ms ?? 0)}</td>
              <td class="right num">{prettyDuration(current.build_duration_ms ?? 0)}</td>
              <td class={`right num ${tone(build) ?? ""}`}>{signed(build, prettyDuration(Math.abs(build)))}</td>
            </tr>
            {delta.analytics_available && now && before && (
              <>
                <tr>
                  <td>Server errors</td>
                  <td class="right num">{formatRate(before.server_error_rate)}</td>
                  <td class="right num">{formatRate(now.server_error_rate)}</td>
                  <td class={`right num ${tone(errors) ?? ""}`}>{signed(errors, `${Math.abs(errors).toFixed(1)} points`)}</td>
                </tr>
                <tr>
                  <td>Requests</td>
                  <td class="right num">{before.requests.toLocaleString()}</td>
                  <td class="right num">{now.requests.toLocaleString()}</td>
                  <td class="right num">{signed(requests, Math.abs(requests).toLocaleString())}</td>
                </tr>
                <tr>
                  <td>Traffic</td>
                  <td class="right num">{formatBytes(before.bandwidth_bytes)}</td>
                  <td class="right num">{formatBytes(now.bandwidth_bytes)}</td>
                  <td />
                </tr>
              </>
            )}
          </tbody>
        </table>
      ) : (
        <p class="quiet">{delta.analytics_note || "There is no earlier successful deployment to compare with."}</p>
      )}
      {previous && <p class="quiet">{delta.analytics_available ? `Traffic in the first ${plural(Math.max(1, Math.round((delta.window.seconds || 0) / 60)), "minute")} after each deployment.` : delta.analytics_note}</p>}
    </div>
  );
}
