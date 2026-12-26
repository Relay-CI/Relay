// What a lane is doing, and what you can do with it. Used by the lane tabs,
// Overview, Lanes and Settings so that they always agree.
import { useState } from "preact/hooks";
import { createDeploy, deleteLane, restartApp, rollback, saveAppConfig, startApp, stopApp, type AppTarget } from "../lib/api.ts";
import { isDirectMode, computeConfiguredURL, computePreviewURL, laneName } from "../lib/format.ts";
import { navigate } from "../lib/router.tsx";
import { getState, isActive, projectPath, refresh, type Lane } from "../lib/store.ts";
import { Button, Dialog, Field, Input, Note, Segmented, Select, confirm, useAction, type Option, type Tone } from "../ui/kit.tsx";

export function laneState(lane: Lane): { tone: Tone; label: string } {
  if (isActive(lane.latestDeploy)) return { tone: "busy", label: lane.latestDeploy!.status === "queued" ? "Queued" : "Deploying" };
  if (lane.stopped) return { tone: "idle", label: "Stopped" };
  if (lane.running) return lane.rollout_status === "monitoring" ? { tone: "busy", label: "Rolling out" } : { tone: "ok", label: "Running" };
  if (lane.has_deployed === false || (!lane.has_deployed && !lane.latestDeploy)) return { tone: "idle", label: "Not deployed" };
  // Only live events say whether a lane runs. Until the first one, do not guess.
  if (lane.running === undefined) return { tone: "idle", label: "Checking" };
  return { tone: "danger", label: "Not running" };
}

export function laneURL(lane: Lane): string {
  // TCP, UDP and worker lanes have no page to open.
  if (isDirectMode(lane.mode)) return "";
  return computeConfiguredURL(lane) || computePreviewURL(lane, lane.latestDeploy ?? null);
}

export const isTemporary = (env: string) => env === "dev" || env === "preview";

/** Refreshes the live data after a change without delaying the message. */
function changed() {
  void refresh().catch(() => {});
}

export function useLaneActions() {
  const { busy, run } = useAction();
  const act = async (name: string, lane: AppTarget, action: () => Promise<unknown>, done: string) => {
    const ok = await run(`${name}:${lane.env}/${lane.branch}`, action, done);
    if (ok) changed();
    return ok;
  };
  return {
    busy,
    isBusy: (lane: AppTarget) => busy.endsWith(`:${lane.env}/${lane.branch}`),
    start: (lane: Lane) => act("start", lane, () => startApp(lane), `${laneName(lane)} started`),
    async stop(lane: Lane) {
      const ok = await confirm({ title: `Stop ${laneName(lane)}?`, body: "The app goes offline until you start it again. Its data and settings stay.", action: "Stop lane" });
      return ok && act("stop", lane, () => stopApp(lane), `${laneName(lane)} stopped`);
    },
    restart: (lane: Lane) => act("restart", lane, () => restartApp(lane), `${laneName(lane)} is restarting`),
    extend: (lane: Lane) => act("extend", lane, () => saveAppConfig(lane, { expires_at: Math.max(Date.now(), lane.expires_at ?? 0) + 24 * 3600_000 }), `${laneName(lane)} stays up 24 hours longer`),
    async rollback(lane: Lane) {
      const ok = await confirm({ title: `Roll back ${laneName(lane)}?`, body: "Relay puts the previous version of this lane back into service.", action: "Roll back" });
      return ok && act("rollback", lane, () => rollback({ app: lane.app, env: lane.env, branch: lane.branch }), "Rollback queued");
    },
    async remove(lane: Lane) {
      const ok = await confirm({
        title: `Delete ${laneName(lane)}?`,
        body: (
          <p>
            This removes the running app, workspace, deployments and settings of <strong>{laneName(lane)}</strong> in {lane.app}. You cannot undo it.
          </p>
        ),
        action: "Delete lane",
        typed: "DELETE",
      });
      return ok && act("delete", lane, () => deleteLane(lane), `${laneName(lane)} deleted`);
    },
  };
}

// The server knows these four. Any other name is refused.
export const ENVS: Option[] = [
  { value: "prod", label: "Production" },
  { value: "staging", label: "Staging" },
  { value: "dev", label: "Development" },
  { value: "preview", label: "Preview" },
];

const ENGINES: Option[] = [
  { value: "docker", label: "Docker", hint: "The default. Runs everything Relay offers." },
  { value: "station", label: "Station", hint: "Experimental, for Linux and WSL. Its databases and volumes are separate from Docker, and Relay does not copy data between the two." },
];

const MODES: Option[] = [
  { value: "port", label: "HTTP", hint: "Relay forwards web traffic to your app." },
  { value: "traefik", label: "Static", hint: "Published on a domain Relay manages. Static sites are detected when you deploy." },
];

export function CreateLane({ project, onClose }: { project?: string; onClose: () => void }) {
  const [name, setName] = useState("");
  const [env, setEnv] = useState(project ? "dev" : "prod");
  const [branch, setBranch] = useState(project ? "" : "main");
  const [engine, setEngine] = useState("docker");
  const [mode, setMode] = useState("port");
  const { busy, run } = useAction();
  const app = project ?? name.trim();
  const { projects } = getState();
  const exists = projects.find((p) => p.name === app)?.envs.some((e) => e.env === env && e.branch === branch.trim());
  const taken = !project && projects.some((p) => p.name === app);
  async function submit() {
    if (!app || !branch.trim() || exists || taken) return;
    const lane = { app, env, branch: branch.trim() };
    const ok = await run("create", async () => {
      await saveAppConfig(lane, { engine, mode });
      await refresh();
    }, project ? `${laneName(lane)} created. Deploy to bring it online.` : `${app} created. Deploy to bring it online.`);
    if (!ok) return;
    onClose();
    void navigate(projectPath(app, "", lane));
  }
  return (
    <Dialog
      title={project ? `New lane in ${project}` : "New project"}
      onClose={onClose}
      onSubmit={submit}
      footer={
        <>
          <Button onClick={onClose}>Cancel</Button>
          <Button type="submit" tone="primary" busy={busy !== ""} disabled={!app || !branch.trim() || exists || taken}>
            {project ? "Create lane" : "Create project"}
          </Button>
        </>
      }
    >
      {!project && (
        <Field label="Project name" error={taken ? "A project with this name exists." : undefined}>
          <Input value={name} onInput={setName} placeholder="my-app" required autofocus />
        </Field>
      )}
      <div class="form">
        <Field label="Environment">
          <Select value={env} options={ENVS} onChange={setEnv} />
        </Field>
        <Field label="Branch" error={exists && project ? "This lane exists." : undefined}>
          <Input value={branch} onInput={setBranch} placeholder={project ? "feature/checkout" : undefined} required />
        </Field>
      </div>
      <Segmented showLabel label="Engine" value={engine} options={ENGINES} onChange={setEngine} />
      <Segmented showLabel label="Routing" value={mode} options={MODES} onChange={setMode} />
    </Dialog>
  );
}

export function DeployDialog({ lane, lanes, onClose }: { lane: Lane; lanes: Lane[]; onClose: () => void }) {
  const [source, setSource] = useState("workspace");
  const [target, setTarget] = useState(laneName(lane));
  const { busy, run } = useAction();
  const to = lanes.find((l) => laneName(l) === target) ?? lane;
  const needsRepo = source === "git" && !lane.repo_url;
  async function submit() {
    if (needsRepo) return;
    let id = "";
    const ok = await run("deploy", async () => {
      const deploy = await createDeploy({ app: lane.app, env: to.env, branch: to.branch, repo_url: lane.repo_url ?? "", source, workspace_env: lane.env, workspace_branch: lane.branch });
      id = deploy?.id ?? "";
    });
    if (!ok) return;
    changed();
    onClose();
    void navigate(projectPath(lane.app, id ? `deployments/${id}` : "deployments", to));
  }
  return (
    <Dialog
      title={`Deploy ${lane.app}`}
      onClose={onClose}
      onSubmit={submit}
      footer={
        <>
          <Button onClick={onClose}>Cancel</Button>
          <Button type="submit" tone="primary" busy={busy !== ""} disabled={needsRepo}>
            Deploy to {laneName(to)}
          </Button>
        </>
      }
    >
      <Segmented
        showLabel
        label="Source"
        value={source}
        onChange={setSource}
        options={[
          { value: "workspace", label: "Workspace", hint: `Rebuilds the files last synced to ${laneName(lane)}.` },
          { value: "git", label: "Git", hint: `Fetches ${to.branch} from the lane's repository.` },
        ]}
      />
      {needsRepo && <Note tone="warn">This lane has no repository. Add one in Settings, under Repository.</Note>}
      <Field label="Deploy to">
        <Select value={target} options={lanes.map((l) => ({ value: laneName(l), label: laneName(l) === laneName(lane) ? `${laneName(l)} (this lane)` : laneName(l) }))} onChange={setTarget} />
      </Field>
    </Dialog>
  );
}
