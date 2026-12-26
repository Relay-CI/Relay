import { useMemo, useState } from "preact/hooks";
import { Search } from "lucide-preact";
import { ago, deployDurationLabel, deployName, deployPhaseText, laneName, logLineTone, plural, runtimeFilterMatches } from "../lib/format.ts";
import { Link, setSearch, useLocation } from "../lib/router.tsx";
import { projectPath } from "../lib/store.ts";
import { useDeployLog, useRuntimeLog } from "../lib/stream.ts";
import { Button, Empty, Input, LinkButton, Segmented, Select, Status, deployTone, type Tone } from "../ui/kit.tsx";
import { WithLane, type LaneContext } from "../ui/lane-page.tsx";
import { LogView } from "../ui/log-view.tsx";

const LEVELS = ["all", "error", "warn", "info", "debug"].map((value) => ({ value, label: value === "warn" ? "Warnings" : value === "error" ? "Errors" : value[0].toUpperCase() + value.slice(1) }));
const PERIODS = [
  { value: "1h", label: "1 hour" },
  { value: "6h", label: "6 hours" },
  { value: "24h", label: "24 hours" },
  { value: "7d", label: "7 days" },
];
const LEVEL_TONE: Record<string, string> = { error: "error", fatal: "error", warn: "warn", debug: "quiet" };
const STATES: Record<string, [Tone, string]> = {
  idle: ["idle", "Waiting"],
  connecting: ["busy", "Connecting"],
  live: ["ok", "Live"],
  complete: ["idle", "Stream ended"],
  offline: ["idle", "Offline"],
  error: ["danger", "Failed"],
};

export default function Logs() {
  const { path } = useLocation();
  const builds = path.split("/")[4] === "builds";
  return (
    <WithLane title="Logs">
      {(ctx) => (
        <div class="page page-wide page-fill">
          <LogsHead ctx={ctx} builds={builds} />
          {builds ? <BuildLogs ctx={ctx} /> : <RuntimeLogs ctx={ctx} />}
        </div>
      )}
    </WithLane>
  );
}

function LogsHead({ ctx, builds }: { ctx: LaneContext; builds: boolean }) {
  document.title = "Logs · Relay";
  return (
    <header class="page-head">
      <h1>Logs</h1>
      <nav class="subnav" aria-label="Log type" style={{ border: 0 }}>
        <Link to={projectPath(ctx.project.name, "logs", ctx.lane)} aria-current={builds ? undefined : "page"}>
          App
        </Link>
        <Link to={projectPath(ctx.project.name, "logs/builds", ctx.lane)} aria-current={builds ? "page" : undefined}>
          Builds
        </Link>
      </nav>
    </header>
  );
}

function RuntimeLogs({ ctx: { lane, canDeploy, project } }: { ctx: LaneContext }) {
  const { search } = useLocation();
  const [query, setQuery] = useState("");
  const [target, setTarget] = useState("");
  const period = search.get("since") ?? "1h";
  const level = search.get("level") ?? "all";
  const log = useRuntimeLog(lane, target, period);
  const rows = useMemo(
    () =>
      log.lines
        .filter((entry) => runtimeFilterMatches(entry, level, query))
        .map((entry) => ({ text: entry.message, tone: LEVEL_TONE[entry.level], time: entry.timestamp ? new Date(entry.timestamp).toLocaleTimeString([], { hour12: false }) : "" })),
    [log.lines, level, query],
  );
  const [tone, label] = STATES[log.status] ?? STATES.idle;
  return (
    <>
      <div class="filters">
        <Select aria-label="Container" value={log.targets.some((t) => t.id === target) ? target : ""} onChange={setTarget} options={[{ value: "", label: log.target ? `Automatic: ${log.target.label}` : "Automatic" }, ...log.targets.map((t) => ({ value: t.id, label: t.label || t.id }))]} />
        <Select aria-label="Period" value={period} options={PERIODS} onChange={(v) => setSearch({ since: v === "1h" ? null : v })} />
        <Segmented label="Level" value={level} options={LEVELS} onChange={(v) => setSearch({ level: v === "all" ? null : v })} />
        <span class="search">
          <Search size={14} />
          <Input type="search" aria-label="Filter lines" placeholder="Filter lines" value={query} onInput={setQuery} />
        </span>
        <span class="quiet num">{plural(rows.length, "line")}</span>
        <Status tone={tone}>{label}</Status>
        {(log.status === "error" || log.status === "complete" || log.status === "offline") && (
          <Button small onClick={log.retry}>
            Reconnect
          </Button>
        )}
      </div>
      {log.status === "offline" && !log.lines.length ? (
        <Empty title={`${laneName(lane)} is not running`} action={canDeploy && <LinkButton to={projectPath(project.name, "lanes", lane)}>Go to lanes</LinkButton>}>
          {log.error || log.lane.offlineReason || "Start the lane or deploy to it, and its output appears here."}
        </Empty>
      ) : (
        <LogView
          label="App log"
          rows={rows}
          empty={log.error || (log.status === "connecting" ? "Connecting to the app." : log.lines.length ? "No line matches the filters." : "The app has written nothing in this period.")}
        />
      )}
    </>
  );
}

const TONES: Record<string, string> = { error: "error", danger: "error", warn: "warn", warning: "warn", success: "ok", ok: "ok", info: "info" };

function BuildLogs({ ctx: { lane, deploys, project } }: { ctx: LaneContext }) {
  const { search } = useLocation();
  const list = deploys.filter((d) => d.env === lane.env && d.branch === lane.branch).slice(0, 60);
  const deploy = list.find((d) => d.id === search.get("build")) ?? list[0];
  if (!deploy) {
    return (
      <>
        <span />
        <Empty title="No builds yet">Build output appears here once this lane has been deployed.</Empty>
      </>
    );
  }
  return (
    <>
      <div class="filters">
        <Select
          aria-label="Build"
          class="grow"
          value={deploy.id}
          onChange={(id) => setSearch({ build: id })}
          options={list.map((d) => ({ value: d.id, label: `${deployName(d)} ${deployPhaseText(d)}, ${ago(d.created_at)}${d.commit_message ? `: ${d.commit_message.split("\n")[0].slice(0, 60)}` : ""}` }))}
        />
        <Status tone={deployTone(deploy.status)}>{deployPhaseText(deploy)}</Status>
        <span class="quiet num">{deployDurationLabel(deploy)}</span>
        <LinkButton small to={projectPath(project.name, `deployments/${deploy.id}`, deploy)}>
          Deployment details
        </LinkButton>
      </div>
      <BuildLog key={deploy.id} id={deploy.id} />
    </>
  );
}

function BuildLog({ id }: { id: string }) {
  const log = useDeployLog(id);
  const rows = useMemo(() => log.lines.map((text) => ({ text, tone: TONES[logLineTone(text)] })), [log.lines]);
  return <LogView label="Build log" rows={rows} empty={log.error || (log.status === "connecting" || log.status === "live" ? "Waiting for the first line." : "This build wrote no log, or cleanup removed it.")} />;
}
