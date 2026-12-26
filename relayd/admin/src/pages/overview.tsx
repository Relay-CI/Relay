import { useMemo } from "preact/hooks";
import { ExternalLink } from "lucide-preact";
import type { Deploy } from "../lib/api.ts";
import { accessLabel, ago, computeProjectStats, deployName, deployPhaseText, engineLabel, frameworkLabel, isDirectMode, laneName, modeLabel, plural, trafficModeLabel, hasSlotRollout, formatCommitSHA } from "../lib/format.ts";
import { Link } from "../lib/router.tsx";
import { projectPath, type Lane } from "../lib/store.ts";
import { laneState, laneURL } from "../shell/lane.tsx";
import { Code, CopyButton, Empty, Facts, LinkButton, Page, Section, Status, deployTone, useNow } from "../ui/kit.tsx";
import { WithLane } from "../ui/lane-page.tsx";

export default function Overview() {
  return (
    <WithLane title="Overview">
      {({ project, lane, lanes, deploys }) => {
        const stats = computeProjectStats(deploys);
        const url = laneURL(lane);
        const finished = deploys.filter((d) => d.status === "success" || d.status === "failed" || d.status === "error").length;
        const here = deploys.filter((d) => d.env === lane.env && d.branch === lane.branch);
        const services = project.services.filter((s) => (!s.env || s.env === lane.env) && (!s.branch || s.branch === lane.branch));
        return (
          <Page
            title={project.name}
            intro={[
              plural(lanes.length, "lane"),
              deploys.length ? plural(deploys.length, "recent deployment") : "",
              finished ? `${Math.round(stats.successRate)}% succeeded` : "",
            ]
              .filter(Boolean)
              .join(", ")}
            actions={
              url && (
                <a class="btn btn-primary" href={url} target="_blank" rel="noreferrer">
                  <span>Open app</span>
                  <ExternalLink size={14} />
                </a>
              )
            }
          >
            <Track lanes={lanes} selected={lane} deploys={deploys} />
            <div class="split">
              <Section title={laneName(lane)} actions={<LinkButton small to={projectPath(project.name, "settings", lane)}>Lane settings</LinkButton>}>
                <Facts
                  items={[
                    ["Status", <Status tone={laneState(lane).tone}>{laneState(lane).label}</Status>],
                    [
                      "Address",
                      url ? (
                        <span class="code">
                          <a class="clip" href={url} target="_blank" rel="noreferrer">
                            {url.replace(/^https?:\/\//, "")}
                          </a>
                          <CopyButton value={url} label="Copy address" />
                        </span>
                      ) : isDirectMode(lane.mode) && lane.host_port ? (
                        `Port ${lane.host_port}`
                      ) : (
                        "None yet"
                      ),
                    ],
                    ["Runs on", `${engineLabel(lane.engine)}${lane.buildpack_kind ? `, ${frameworkLabel(lane.buildpack_kind)}` : ""}`],
                    ["Replicas", lane.replicas && lane.replicas > 1 ? `${lane.running_replicas ?? 0} of ${lane.replicas} running` : "1"],
                    ["Routing", isDirectMode(lane.mode) || !lane.mode ? modeLabel(lane.mode) : `${modeLabel(lane.mode)}, ${trafficModeLabel(lane.traffic_mode).toLowerCase()}`],
                    ...(hasSlotRollout(lane) && lane.standby_slot ? [["Old version", "Finishing its last requests"] as [string, string]] : []),
                    ["Access", accessLabel(lane.access_policy)],
                    [
                      "Services",
                      services.length ? (
                        <Link to={projectPath(project.name, "services", lane)}>{services.map((s) => s.name).join(", ")}</Link>
                      ) : (
                        <Link to={projectPath(project.name, "services", lane)}>Add a database or worker</Link>
                      ),
                    ],
                  ]}
                />
              </Section>
              <Section title="Recent deployments" actions={here.length > 0 && <LinkButton small to={projectPath(project.name, "deployments", lane)}>All deployments</LinkButton>}>
                {here.length ? (
                  <ul class="list">
                    {here.slice(0, 8).map((d) => (
                      <DeployLine key={d.id} deploy={d} />
                    ))}
                  </ul>
                ) : (
                  <Empty title="Nothing deployed here yet">
                    Run this in your app's folder to put {laneName(lane)} online.
                    <br />
                    <br />
                    <Code>{`relay deploy --app ${project.name} --env ${lane.env} --branch ${lane.branch} --stream`}</Code>
                  </Empty>
                )}
              </Section>
            </div>
          </Page>
        );
      }}
    </WithLane>
  );
}

function DeployLine({ deploy }: { deploy: Deploy }) {
  return (
    <li>
      <i class={`dot-only tone-${deployTone(deploy.status)}`} />
      <div class="grow">
        <Link class="name clip" style={{ display: "block" }} to={projectPath(deploy.app, `deployments/${deploy.id}`, deploy)}>
          {deploy.commit_message?.split("\n")[0] || `Deployment ${deployName(deploy)}`}
        </Link>
        <span class="sub">
          {deployPhaseText(deploy)}
          {deploy.commit_sha && (
            <>
              {" "}
              <code>{formatCommitSHA(deploy.commit_sha)}</code>
            </>
          )}
          {deploy.deployed_by && ` by ${deploy.deployed_by}`}
        </span>
      </div>
      <time class="quiet num" dateTime={deploy.created_at}>
        {ago(deploy.created_at)}
      </time>
    </li>
  );
}

const HOUR = 3600_000;
const SPANS = [6 * HOUR, 24 * HOUR, 3 * 24 * HOUR, 7 * 24 * HOUR, 14 * 24 * HOUR, 30 * 24 * HOUR, 90 * 24 * HOUR];
const PER_LANE = 24;

/** Each lane's deployments on one shared time axis, now at the right. */
function Track({ lanes, selected, deploys }: { lanes: Lane[]; selected: Lane; deploys: Deploy[] }) {
  const now = useNow(60_000);
  const byLane = useMemo(() => {
    const map = new Map<string, Deploy[]>();
    for (const d of deploys) {
      const key = laneName(d);
      const list = map.get(key) ?? [];
      if (list.length < PER_LANE) list.push(d);
      map.set(key, list);
    }
    return map;
  }, [deploys]);
  const shown = [...byLane.values()].flat();
  if (!shown.length) return null;
  const oldest = Math.min(...shown.map((d) => Date.parse(d.created_at)));
  const span = SPANS.find((s) => s >= now - oldest) ?? Math.ceil((now - oldest) / (30 * 24 * HOUR)) * 30 * 24 * HOUR;
  // A square root scale: the last hours need more room than last month.
  const x = (time: number) => 100 - Math.sqrt(Math.max(0, now - time) / span) * 98;
  const ticks = [1, 0.5, 0.18, 0.04].map((part) => now - span * part);
  return (
    <div class="track" role="group" aria-label="Deployments over time, by lane">
      {lanes.map((lane) => {
        const { tone, label } = laneState(lane);
        const list = byLane.get(laneName(lane)) ?? [];
        const live = list.find((d) => d.status === "success");
        return (
          <div key={laneName(lane)} class="track-row" data-selected={lane === selected || undefined} data-off={tone !== "ok" || undefined}>
            <Link class="track-lane" to={projectPath(lane.app, "", lane)} aria-current={lane === selected ? "true" : undefined}>
              <i class={`dot-only tone-${tone}`} />
              <span class="clip">{laneName(lane)}</span>
            </Link>
            <div class="track-line">
              {live && <span class="track-run" style={{ left: `${x(Date.parse(live.created_at))}%` }} />}
              {[...list].reverse().map((d) => {
                const text = `${deployName(d)} ${deployPhaseText(d).toLowerCase()}, ${ago(d.created_at)}${d.commit_message ? `: ${d.commit_message.split("\n")[0]}` : ""}`;
                return (
                  <Link key={d.id} class={`stop tone-${deployTone(d.status)}`} style={{ left: `${x(Date.parse(d.created_at))}%` }} to={projectPath(d.app, `deployments/${d.id}`, d)} title={text} aria-label={text}>
                    <i />
                  </Link>
                );
              })}
            </div>
            <span class="track-now">{label}</span>
          </div>
        );
      })}
      <div class="track-row track-axis" aria-hidden>
        <div>
          {ticks.map((t) => (
            <span key={t} style={{ left: `${x(t)}%` }}>
              {ago(t)}
            </span>
          ))}
          <span style={{ left: "100%" }}>now</span>
        </div>
      </div>
    </div>
  );
}
