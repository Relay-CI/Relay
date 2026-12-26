import { useState } from "preact/hooks";
import { Clock, Play, Plus, RotateCw, Settings, Square, Trash2, Undo2 } from "lucide-preact";
import { ago, engineLabel, expiryLabel, isDirectMode, laneName, modeLabel, plural, trafficModeLabel } from "../lib/format.ts";
import { Link, navigate } from "../lib/router.tsx";
import { projectPath } from "../lib/store.ts";
import { CreateLane, isTemporary, laneState, laneURL, useLaneActions } from "../shell/lane.tsx";
import { Button, Menu, Page, Status, useNow } from "../ui/kit.tsx";
import { WithLane } from "../ui/lane-page.tsx";

export default function Lanes() {
  const [creating, setCreating] = useState(false);
  const actions = useLaneActions();
  const now = useNow(30_000);
  return (
    <WithLane title="Lanes">
      {({ project, lane: selected, lanes, canDeploy, isOwner }) => (
        <Page
          title="Lanes"
          wide
          intro={`Each lane runs one branch in one environment. ${project.name} has ${plural(lanes.length, "lane")}.`}
          actions={
            canDeploy && (
              <Button tone="primary" icon={<Plus size={15} />} onClick={() => setCreating(true)}>
                New lane
              </Button>
            )
          }
        >
          <div class="table-box">
            <table class="table stack-table">
              <thead>
                <tr>
                  <th>Lane</th>
                  <th>Status</th>
                  <th>Engine</th>
                  <th>Traffic</th>
                  <th>Stops by itself</th>
                  <th />
                </tr>
              </thead>
              <tbody>
                {lanes.map((lane) => {
                  const { tone, label } = laneState(lane);
                  const expiry = isTemporary(lane.env) && !lane.stopped ? expiryLabel(lane.expires_at, now) : null;
                  const url = laneURL(lane);
                  const busy = actions.isBusy(lane);
                  const writable = lane.access_role ? ["owner", "admin", "deployer"].includes(lane.access_role) : canDeploy;
                  return (
                    <tr key={laneName(lane)} aria-current={lane === selected ? "true" : undefined}>
                      <td>
                        <Link class="name" to={projectPath(project.name, "", lane)}>
                          {laneName(lane)}
                        </Link>
                        {url ? (
                          <a class="sub" href={url} target="_blank" rel="noreferrer">
                            {url.replace(/^https?:\/\//, "")}
                          </a>
                        ) : (
                          <span class="sub">No address</span>
                        )}
                      </td>
                      <td>
                        <Status tone={busy ? "busy" : tone}>{busy ? "Working" : label}</Status>
                        <span class="sub">
                          {lane.drain_until && lane.drain_until > now
                            ? `Old version ends ${new Date(lane.drain_until).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" })}`
                            : lane.latestDeploy
                              ? `Deployed ${ago(lane.latestDeploy.created_at)}`
                              : ""}
                        </span>
                      </td>
                      <td>
                        {engineLabel(lane.engine)}
                        {(lane.replicas ?? 1) > 1 && <small>{lane.replicas} replicas</small>}
                      </td>
                      <td>
                        {isDirectMode(lane.mode) || !lane.mode ? modeLabel(lane.mode) : trafficModeLabel(lane.traffic_mode)}
                      </td>
                      <td class={expiry?.urgent ? "tone-warn" : "quiet"} data-label={expiry ? "Stops:" : undefined}>
                        {expiry?.label}
                      </td>
                      <td class="end">
                        <span class="row" style={{ flexWrap: "nowrap", justifyContent: "flex-end", gap: "6px" }}>
                          {writable &&
                            (lane.stopped ? (
                              <Button small icon={<Play size={13} />} disabled={busy} onClick={() => void actions.start(lane)}>
                                Start
                              </Button>
                            ) : (
                              <Button small icon={<RotateCw size={13} />} disabled={busy} onClick={() => void actions.restart(lane)}>
                                Restart
                              </Button>
                            ))}
                          <Menu
                            label={`Actions for ${laneName(lane)}`}
                            items={[
                              { label: "Settings", icon: <Settings size={15} />, onSelect: () => void navigate(projectPath(project.name, "settings", lane)) },
                              writable && expiry && { label: "Keep 24 hours longer", icon: <Clock size={15} />, onSelect: () => void actions.extend(lane), disabled: busy },
                              writable && { label: "Roll back", icon: <Undo2 size={15} />, onSelect: () => void actions.rollback(lane), disabled: busy },
                              writable && !lane.stopped && { label: "Stop", icon: <Square size={15} />, onSelect: () => void actions.stop(lane), disabled: busy },
                              isOwner && { label: "Delete", icon: <Trash2 size={15} />, danger: true, onSelect: () => void actions.remove(lane), disabled: busy },
                            ]}
                          />
                        </span>
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
          {creating && <CreateLane project={project.name} onClose={() => setCreating(false)} />}
        </Page>
      )}
    </WithLane>
  );
}
