import { useEffect, useMemo, useState } from "preact/hooks";
import { ExternalLink } from "lucide-preact";
import { cancelDeploy, getDeployById, type Deploy } from "../lib/api.ts";
import { buildLogStats, computePreviewURL, deployDurationLabel, deployName, deployPhaseText, engineLabel, formatCommitSHA, formatDateTime, laneName, logLineTone, modeLabel, oldTargetLabel, operationLabel, plural, rolloutStrategy, shortImageTag, trafficModeLabel } from "../lib/format.ts";
import { Link, useLocation } from "../lib/router.tsx";
import { useQuery } from "../lib/query.ts";
import { isActive, projectPath, refresh, type Lane } from "../lib/store.ts";
import { useDeployLog } from "../lib/stream.ts";
import { useLaneActions } from "../shell/lane.tsx";
import { Button, Code, Empty, Facts, LoadError, Note, Page, Section, Skeleton, Status, confirm, deployTone, useAction, useNow } from "../ui/kit.tsx";
import { WithLane, type LaneContext } from "../ui/lane-page.tsx";
import { LogView } from "../ui/log-view.tsx";

export default function Deployment() {
  const id = decodeURIComponent(useLocation().path.split("/")[4] ?? "");
  return <WithLane title="Deployment">{(ctx) => <Loader ctx={ctx} id={id} />}</WithLane>;
}

/** The live list holds the last 200. Older deployments are fetched by ID. */
function Loader({ ctx, id }: { ctx: LaneContext; id: string }) {
  const known = ctx.deploys.find((d) => d.id === id);
  const query = useQuery<Deploy>(known ? null : `deploy/${id}`, () => getDeployById(id));
  const deploy = known ?? query.data;
  if (deploy) return <Detail ctx={ctx} deploy={deploy} />;
  return (
    <Page title="Deployment">
      {query.error ? (
        /not found|404/i.test(query.error) ? <Empty title="This deployment no longer exists">Deployments are removed together with their lane.</Empty> : <LoadError what="this deployment" error={query.error} retry={query.refresh} />
      ) : (
        <Skeleton rows={6} />
      )}
    </Page>
  );
}

const TONES: Record<string, string> = { error: "error", danger: "error", warn: "warn", warning: "warn", success: "ok", ok: "ok", info: "info" };

function Detail({ ctx, deploy }: { ctx: LaneContext; deploy: Deploy }) {
  const { project, lanes, deploys, canDeploy } = ctx;
  const lane: Lane | undefined = lanes.find((l) => l.env === deploy.env && l.branch === deploy.branch);
  const log = useDeployLog(deploy.id);
  const { busy, run } = useAction();
  const actions = useLaneActions();
  const [only, setOnly] = useState<"" | "error" | "warn">("");
  const active = isActive(deploy);
  useNow(active ? 1000 : 60_000);

  // The log ends a moment before the next live event.
  useEffect(() => {
    if (active && log.status !== "live" && log.status !== "connecting") void refresh().catch(() => {});
  }, [log.status]);
  // The stream can outlive a build that failed; the deployment knows when it is over.
  const writing = active && (log.status === "live" || log.status === "connecting");

  const rows = useMemo(() => log.lines.map((text) => ({ text, tone: TONES[logLineTone(text)] })), [log.lines]);
  const shown = only ? rows.filter((r) => r.tone === only) : rows;
  const stats = useMemo(() => buildLogStats(log.lines), [log.lines]);
  const newest = deploys.find((d) => d.env === deploy.env && d.branch === deploy.branch && d.status === "success");
  const preview = lane ? computePreviewURL(lane, deploy) : deploy.preview_url;
  const services = project.services.filter((s) => (!s.env || s.env === deploy.env) && (!s.branch || s.branch === deploy.branch));
  const title = deploy.commit_message?.split("\n")[0] || `Deployment ${deployName(deploy)}`;

  const cancel = async () => {
    const ok = await confirm({ title: `Cancel deployment ${deployName(deploy)}?`, body: "The build stops. The version that is online now stays online.", action: "Cancel deployment", cancel: "Keep going" });
    if (ok && (await run("cancel", () => cancelDeploy(deploy.id), "Deployment cancelled"))) void refresh().catch(() => {});
  };

  return (
    <Page
      wide
      title={title}
      intro={
        <span class="row">
          <Status tone={deployTone(deploy.status)}>{deployPhaseText(deploy)}</Status>
          <span>
            {operationLabel(deploy.source)} to <Link to={projectPath(project.name, "", deploy)}>{laneName(deploy)}</Link>, {formatDateTime(deploy.created_at)}
          </span>
        </span>
      }
      actions={
        <>
          {active && canDeploy && (
            <Button tone="danger" busy={busy === "cancel"} onClick={() => void cancel()}>
              Cancel deployment
            </Button>
          )}
          {lane && canDeploy && deploy.id === newest?.id && deploy.previous_image_tag && (
            <Button busy={actions.isBusy(lane)} onClick={() => void actions.rollback(lane)}>
              Roll back
            </Button>
          )}
          {preview && deploy.status === "success" && (
            <a class="btn btn-primary" href={preview} target="_blank" rel="noreferrer">
              <span>Open app</span>
              <ExternalLink size={14} />
            </a>
          )}
        </>
      }
    >
      {deploy.error && (
        <Note tone="danger" title="Why it failed">
          {deploy.error}
        </Note>
      )}
      <Section
        title="Build log"
        actions={
          <>
            <span class="quiet num">{plural(stats.total, "line")}</span>
            {(["error", "warn"] as const).map((tone) => {
              const n = rows.filter((r) => r.tone === tone).length;
              return n ? (
                <Button key={tone} small tone={only === tone ? "plain" : "quiet"} aria-pressed={only === tone} onClick={() => setOnly(only === tone ? "" : tone)}>
                  {tone === "error" ? plural(n, "error") : plural(n, "warning")}
                </Button>
              ) : null;
            })}
            <Status tone={writing ? "busy" : deployTone(log.status === "error" ? "error" : "complete")}>
              {writing ? (log.status === "live" ? "Live" : "Connecting") : log.status === "error" ? "Unavailable" : "Complete"}
            </Status>
          </>
        }
      >
        <div style={{ height: "clamp(320px, 58vh, 720px)" }}>
          <LogView label="Build log" rows={shown} empty={log.error || (log.status === "connecting" || log.status === "live" ? "Waiting for the first line." : "This deployment wrote no log, or cleanup removed it.")} />
        </div>
      </Section>
      <Section title="Details">
        <div class="columns">
          <Facts
            items={[
              ["ID", <Code>{deploy.id}</Code>],
              ["Commit", deploy.commit_sha ? <span title={deploy.commit_sha}><Code>{formatCommitSHA(deploy.commit_sha)}</Code></span> : "Not from a commit"],
              ["Deployed by", deploy.deployed_by || "–"],
              ["Duration", deployDurationLabel(deploy)],
              ["New image", deploy.image_tag ? <Code>{shortImageTag(deploy.image_tag)}</Code> : "–"],
              ["Replaced image", deploy.previous_image_tag ? <Code>{shortImageTag(deploy.previous_image_tag)}</Code> : "–"],
            ]}
          />
          {lane && (
            <Facts
              items={[
                ["Engine", engineLabel(lane.engine)],
                ["Routing", modeLabel(lane.mode)],
                ["Traffic", trafficModeLabel(lane.traffic_mode)],
                ["Rollout", rolloutStrategy(lane)],
                ["Old version", oldTargetLabel(lane)],
                ["Services", plural(services.length, "service")],
              ]}
            />
          )}
        </div>
      </Section>
    </Page>
  );
}
