import { useState } from "preact/hooks";
import { Search } from "lucide-preact";
import { cancelDeploy, type Deploy } from "../lib/api.ts";
import { ACTIVE_STATUSES, ago, deployDurationLabel, deployName, deployPhaseText, engineLabel, formatCommitSHA, formatDateTime, laneName, operationLabel } from "../lib/format.ts";
import { Link, setSearch, useLocation, navigate } from "../lib/router.tsx";
import { isActive, projectPath, refresh } from "../lib/store.ts";
import { Button, Code, Empty, Input, Page, Segmented, Status, confirm, deployTone, useAction, useNow } from "../ui/kit.tsx";
import { WithLane } from "../ui/lane-page.tsx";

const FILTERS = [
  { value: "all", label: "All" },
  { value: "active", label: "In progress" },
  { value: "success", label: "Succeeded" },
  { value: "failed", label: "Failed" },
];
const PAGE = 50;

function matches(deploy: Deploy, status: string, query: string): boolean {
  if (status === "active" && !ACTIVE_STATUSES.has(deploy.status)) return false;
  if (status === "success" && deploy.status !== "success") return false;
  if (status === "failed" && deploy.status !== "failed" && deploy.status !== "error") return false;
  const q = query.trim().toLowerCase();
  return !q || [deploy.id, deploy.commit_sha, deploy.commit_message, deploy.branch, deploy.deployed_by, deploy.build_number ? `#${deploy.build_number}` : ""].some((v) => v?.toLowerCase().includes(q));
}

export default function Deployments() {
  const { search } = useLocation();
  const [query, setQuery] = useState("");
  const [count, setCount] = useState(PAGE);
  const { busy, run } = useAction();
  useNow(30_000);
  const status = search.get("status") ?? "all";
  const every = search.get("scope") === "project";
  return (
    <WithLane title="Deployments">
      {({ project, lane, lanes, deploys, canDeploy }) => {
        const scoped = every ? deploys : deploys.filter((d) => d.env === lane.env && d.branch === lane.branch);
        const list = scoped.filter((d) => matches(d, status, query));
        const engineOf = new Map(lanes.map((l) => [laneName(l), engineLabel(l.engine)]));
        const cancel = async (d: Deploy) => {
          const ok = await confirm({ title: `Cancel deployment ${deployName(d)}?`, body: "The build stops. The version that is online now stays online.", action: "Cancel deployment", cancel: "Keep going" });
          if (ok && (await run(d.id, () => cancelDeploy(d.id), "Deployment cancelled"))) void refresh().catch(() => {});
        };
        return (
          <Page title="Deployments" wide>
            <div class="stack">
              <div class="filters">
                {lanes.length > 1 && (
                  <Segmented
                    label="Lanes"
                    value={every ? "project" : "lane"}
                    onChange={(v) => setSearch({ scope: v === "project" ? v : null })}
                    options={[
                      { value: "lane", label: laneName(lane) },
                      { value: "project", label: "All lanes" },
                    ]}
                  />
                )}
                <Segmented label="Status" value={status} onChange={(v) => setSearch({ status: v === "all" ? null : v })} options={FILTERS} />
                <span class="search">
                  <Search size={14} />
                  <Input type="search" aria-label="Search deployments" placeholder="Commit, message, ID or person" value={query} onInput={setQuery} />
                </span>
              </div>
              {list.length === 0 ? (
                scoped.length === 0 ? (
                  <Empty title="No deployments yet">
                    Deploy with the button above, or from your app's folder.
                    <br />
                    <br />
                    <Code>{`relay deploy --app ${project.name} --env ${lane.env} --branch ${lane.branch} --stream`}</Code>
                  </Empty>
                ) : (
                  <Empty
                    title="No deployment matches"
                    action={
                      <Button
                        onClick={() => {
                          setQuery("");
                          setSearch({ status: null });
                        }}
                      >
                        Clear filters
                      </Button>
                    }
                  />
                )
              ) : (
                <div class="table-box">
                  <table class="table stack-table">
                    <thead>
                      <tr>
                        <th>Deployment</th>
                        <th>Status</th>
                        {every && <th>Lane</th>}
                        <th>Source</th>
                        <th>Engine</th>
                        <th class="right">Duration</th>
                        <th class="right">Started</th>
                        <th />
                      </tr>
                    </thead>
                    <tbody>
                      {list.slice(0, count).map((d) => {
                        const to = projectPath(d.app, `deployments/${d.id}`, d);
                        return (
                          <tr
                            key={d.id}
                            class="link"
                            onClick={(e) => {
                              if (!(e.target as Element).closest("a, button") && !window.getSelection()?.toString()) void navigate(to);
                            }}
                          >
                            <td style={{ maxWidth: "420px" }}>
                              <Link class="name clip" style={{ display: "block" }} to={to}>
                                {d.commit_message?.split("\n")[0] || `Deployment ${deployName(d)}`}
                              </Link>
                              <span class="sub">
                                {deployName(d)}
                                {d.commit_sha && (
                                  <>
                                    {" "}
                                    <code>{formatCommitSHA(d.commit_sha)}</code>
                                  </>
                                )}
                                {d.deployed_by && ` by ${d.deployed_by}`}
                              </span>
                            </td>
                            <td>
                              <Status tone={deployTone(d.status)}>{deployPhaseText(d)}</Status>
                            </td>
                            {every && <td>{laneName(d)}</td>}
                            <td class="quiet">{operationLabel(d.source)}</td>
                            <td class="quiet">{engineOf.get(laneName(d)) ?? "–"}</td>
                            <td class="right quiet" data-label="Took">{deployDurationLabel(d)}</td>
                            <td class="right quiet" title={formatDateTime(d.created_at)}>
                              {ago(d.created_at)}
                            </td>
                            <td class="end">
                              {isActive(d) && canDeploy && (
                                <Button small tone="danger" busy={busy === d.id} onClick={() => void cancel(d)}>
                                  Cancel
                                </Button>
                              )}
                            </td>
                          </tr>
                        );
                      })}
                    </tbody>
                  </table>
                </div>
              )}
              {list.length > count && (
                <Button class="more" onClick={() => setCount(count + PAGE)}>
                  Show {Math.min(PAGE, list.length - count)} more
                </Button>
              )}
            </div>
          </Page>
        );
      }}
    </WithLane>
  );
}
