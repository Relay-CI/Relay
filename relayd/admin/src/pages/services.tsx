import { useState } from "preact/hooks";
import { Download, Plus, RotateCw } from "lucide-preact";
import { backupDownloadURL, createBackup, deleteBackup, deleteCompanion, getBackups, getCompanions, restartCompanion, restoreBackup, saveCompanion, type AppTarget, type Companion, type CompanionConfig, type DatabaseBackup } from "../lib/api.ts";
import { ago, defaultCompanionDraft, envToText, formatBytes, formatDateTime, laneName, prettyCompanionType, textToEnv } from "../lib/format.ts";
import { prefetch, useQuery } from "../lib/query.ts";
import { refresh, type Lane } from "../lib/store.ts";
import { Button, Dialog, Empty, Field, Input, LoadError, Menu, Note, NumberInput, Page, Section, Segmented, Select, Skeleton, Status, TextArea, confirm, useAction } from "../ui/kit.tsx";
import { WithLane, type LaneContext } from "../ui/lane-page.tsx";

const KINDS: { kind: string; text: string }[] = [
  { kind: "relaydb", text: "Relay's tuned Postgres, with connection pooling" },
  { kind: "postgres", text: "The standard Postgres image" },
  { kind: "redis", text: "Cache, queues and sessions" },
  { kind: "mysql", text: "The standard MySQL image" },
  { kind: "mongo", text: "The standard MongoDB image" },
  { kind: "worker", text: "Background jobs from your own image" },
  { kind: "custom", text: "Any other container image" },
];
const PROFILES = [
  { value: "auto", label: "Automatic: fits this server" },
  { value: "starter", label: "Starter: 512 MB" },
  { value: "balanced", label: "Balanced: 2 GB" },
  { value: "throughput", label: "Throughput: 8 GB" },
];

const keyOf = (t: AppTarget) => `companions/${t.app}/${t.env}/${t.branch}`;
const backupsKey = (t: AppTarget) => `backups/${t.app}/${t.env}/${t.branch}`;

export function preload(lane: AppTarget) {
  prefetch(keyOf(lane), () => getCompanions(lane));
  prefetch(backupsKey(lane), () => getBackups(lane));
}

/** The server backs up Postgres databases that run in Docker. */
const canBackUp = (c: Companion) => ["relaydb", "postgres"].includes(c.config.type ?? "");

export default function Services() {
  return <WithLane title="Services">{(ctx) => <ServiceList key={keyOf(ctx.lane)} ctx={ctx} />}</WithLane>;
}

function ServiceList({ ctx: { lane, project, canDeploy } }: { ctx: LaneContext }) {
  const services = useQuery(keyOf(lane), () => getCompanions(lane), { poll: 15_000 });
  const backups = useQuery(backupsKey(lane), () => getBackups(lane), { poll: 10_000 });
  const [draft, setDraft] = useState<{ config: CompanionConfig; existing?: string } | null>(null);
  const { busy, run } = useAction();
  const list = services.data ?? [];
  const docker = (lane.engine || "docker") === "docker";
  const reload = () => {
    void services.refresh().catch(() => {});
    void refresh().catch(() => {});
  };
  const add = (kind: string) => setDraft({ config: { ...defaultCompanionDraft(kind), ...(kind === "mysql" ? { name: "db", type: "mysql", version: "8.4", image: "", port: 3306 } : kind === "mongo" ? { name: "db", type: "mongo", version: "8", image: "", port: 27017 } : {}) } });

  const backUp = async (name: string) => {
    if (await run(`backup/${name}`, () => createBackup(lane, name), `Backing up ${name}`)) void backups.refresh().catch(() => {});
  };
  const restart = async (name: string) => {
    if (await run(`restart/${name}`, () => restartCompanion(lane, name), `${name} restarted`)) reload();
  };
  const remove = async (name: string) => {
    if (!(await confirm({ title: `Delete ${name}?`, body: "This stops the service and removes it from the lane. Take a backup first if you need its data.", action: "Delete service", typed: name }))) return;
    if (await run(`delete/${name}`, () => deleteCompanion(lane, name), `${name} deleted`)) reload();
  };

  const addMenu = (
    <Menu label="Add service" class="btn btn-primary" items={KINDS.map(({ kind, text }) => ({ label: prettyCompanionType(kind), hint: text, onSelect: () => add(kind) }))}>
      <Plus size={15} />
      <span>Add service</span>
    </Menu>
  );
  return (
    <Page title="Services" wide intro={`Databases, caches and workers that run next to ${laneName(lane)}. Your app receives their addresses as environment variables.`} actions={canDeploy && addMenu}>
      {services.error && <LoadError what="services" error={services.error} retry={services.refresh} />}
      {services.loading && <Skeleton />}
      {services.data && !list.length && <Empty title="No services on this lane">Add a database or worker, and Relay starts it together with the app.</Empty>}
      {list.length > 0 && (
        <div class="table-box">
          <table class="table stack-table">
            <thead>
              <tr>
                <th>Service</th>
                <th>Status</th>
                <th>Type</th>
                <th>Port</th>
                <th>Managed in</th>
                <th />
              </tr>
            </thead>
            <tbody>
              {list.map((c) => {
                const name = c.config.name ?? "";
                // Only the project list knows whether the container is up.
                const running = project.services.some((s) => s.name === name && s.env === lane.env && s.branch === lane.branch && s.running);
                const off = c.config.stopped || c.config.disabled;
                const port = c.running?.port || c.config.port;
                const hostPort = c.running?.host_port || c.config.host_port;
                const working = busy.endsWith(`/${name}`);
                return (
                  <tr key={name}>
                    <td>
                      <span class="name">{name}</span>
                      {c.config.image && <span class="sub mono">{c.config.image}</span>}
                    </td>
                    <td>
                      <Status tone={working ? "busy" : running ? "ok" : off ? "idle" : "danger"}>{working ? "Working" : running ? "Running" : off ? "Off" : "Not running"}</Status>
                    </td>
                    <td>
                      {prettyCompanionType(c.config.type)} {c.config.version}
                      {c.config.type === "relaydb" && <small>{c.config.profile || "auto"} profile</small>}
                    </td>
                    <td class="num" data-label={port ? "Port" : undefined}>
                      {port || null}
                      {hostPort ? <small>{hostPort} on the server</small> : null}
                    </td>
                    <td class="quiet">
                      {c.managed ? "This page" : "relay.config.json"}
                      {c.updated_at ? <small>Changed {ago(c.updated_at)}</small> : null}
                    </td>
                    <td class="end">
                      {canDeploy && (
                        <span class="row" style={{ flexWrap: "nowrap", justifyContent: "flex-end", gap: "6px" }}>
                          <Button small onClick={() => setDraft({ config: { ...defaultCompanionDraft(c.config.type ?? "custom"), image: "", command: "", ...c.config }, existing: name })}>
                            Edit
                          </Button>
                          <Menu
                            label={`Actions for ${name}`}
                            items={[
                              { label: "Restart", icon: <RotateCw size={15} />, onSelect: () => void restart(name), disabled: working },
                              docker && canBackUp(c) && { label: "Back up now", icon: <Download size={15} />, onSelect: () => void backUp(name), disabled: working || !running, hint: running ? undefined : "The service has to run" },
                              { label: "Delete", danger: true, onSelect: () => void remove(name), disabled: working },
                            ]}
                          />
                        </span>
                      )}
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      )}
      <Backups lane={lane} canDeploy={canDeploy} query={backups} />
      {draft && (
        <Editor
          lane={lane}
          start={draft.config}
          existing={draft.existing}
          taken={list.map((c) => c.config.name ?? "")}
          onClose={() => setDraft(null)}
          onSaved={() => {
            setDraft(null);
            reload();
          }}
        />
      )}
    </Page>
  );
}

function Backups({ lane, canDeploy, query }: { lane: Lane; canDeploy: boolean; query: ReturnType<typeof useQuery<DatabaseBackup[]>> }) {
  const { busy, run } = useAction();
  const list = query.data ?? [];
  const restore = async (b: DatabaseBackup) => {
    const ok = await confirm({
      title: `Restore ${b.service}?`,
      body: (
        <>
          <p>
            Relay replaces the current data of <strong>{b.service}</strong> in {laneName(lane)} with the backup from {formatDateTime(new Date(b.created_at).toISOString())}.
          </p>
          <p>Everything written since then is lost.</p>
        </>
      ),
      action: "Restore backup",
      typed: "RESTORE",
    });
    if (ok && (await run(b.id, () => restoreBackup(b.id), `Restoring ${b.service}`))) void query.refresh().catch(() => {});
  };
  const remove = async (b: DatabaseBackup) => {
    if (!(await confirm({ title: "Delete this backup?", body: `The backup of ${b.service} from ${formatDateTime(new Date(b.created_at).toISOString())} is removed from the server.`, action: "Delete backup" }))) return;
    if (await run(b.id, () => deleteBackup(b.id), "Backup deleted")) void query.refresh().catch(() => {});
  };
  return (
    <Section title="Backups" intro="Copies of your Postgres databases, stored on this server. Download the ones you want to keep elsewhere.">
      {query.error && <LoadError what="backups" error={query.error} retry={query.refresh} />}
      {lane.engine === "station" && <p class="quiet">Databases on the Station engine cannot be backed up here yet.</p>}
      {lane.engine !== "station" && query.data && !list.length && <p class="quiet">No backups yet. Open the menu of a running Postgres database and choose Back up now.</p>}
      {list.length > 0 && (
        <div class="table-box">
          <table class="table stack-table">
            <thead>
              <tr>
                <th>Service</th>
                <th>Taken</th>
                <th>Status</th>
                <th class="right">Size</th>
                <th />
              </tr>
            </thead>
            <tbody>
              {list.map((b) => (
                <tr key={b.id}>
                  <td>
                    <span class="name">{b.service}</span>
                    <span class="sub">{prettyCompanionType(b.kind)}</span>
                  </td>
                  <td title={formatDateTime(new Date(b.created_at).toISOString())}>{ago(b.created_at)}</td>
                  <td>
                    <Status tone={b.status === "succeeded" ? "ok" : b.status === "failed" ? "danger" : "busy"}>{b.status === "succeeded" ? "Complete" : b.status === "failed" ? "Failed" : "Running"}</Status>
                    {b.error && <small>{b.error}</small>}
                    {b.restore_status && (
                      <small>
                        Restore {b.restore_status}
                        {b.restored_at ? ` ${ago(b.restored_at)}` : ""}
                        {b.restore_error ? `: ${b.restore_error}` : ""}
                      </small>
                    )}
                  </td>
                  <td class="right" title={b.sha256 ? `SHA-256 ${b.sha256}` : undefined}>
                    {b.size_bytes ? formatBytes(b.size_bytes) : null}
                  </td>
                  <td class="end">
                    <span class="row" style={{ flexWrap: "nowrap", justifyContent: "flex-end", gap: "6px" }}>
                      {b.status === "succeeded" && canDeploy && (
                        <a class="btn btn-plain btn-small" href={backupDownloadURL(b.id)} download>
                          <Download size={13} />
                          <span>Download</span>
                        </a>
                      )}
                      {canDeploy && b.status !== "running" && (
                        <Menu
                          label={`Actions for the backup of ${b.service}`}
                          items={[
                            b.status === "succeeded" && { label: "Restore", onSelect: () => void restore(b), disabled: busy === b.id || b.restore_status === "running" },
                            { label: "Delete", danger: true, onSelect: () => void remove(b), disabled: busy === b.id || b.restore_status === "running" },
                          ]}
                        />
                      )}
                    </span>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </Section>
  );
}

function Editor({ lane, start, existing, taken, onClose, onSaved }: { lane: AppTarget; start: CompanionConfig; existing?: string; taken: string[]; onClose: () => void; onSaved: () => void }) {
  const [c, setConfig] = useState(start);
  const [env, setEnv] = useState(envToText(start.env));
  const [volumes, setVolumes] = useState((start.volumes ?? []).join("\n"));
  const { busy, run } = useAction();
  const set = (patch: Partial<CompanionConfig>) => setConfig({ ...c, ...patch });
  const own = c.type === "worker" || c.type === "custom";
  const name = c.name?.trim() ?? "";
  const clash = name !== existing && taken.includes(name);
  const lines = env.split("\n").filter((l) => l.trim() && l.indexOf("=") < 1).length;
  async function submit() {
    if (!name || clash || lines) return;
    const payload = { ...c, name, env: textToEnv(env), volumes: volumes.split("\n").map((v) => v.trim()).filter(Boolean) };
    if (await run("save", () => saveCompanion(lane, payload), existing ? `${name} saved` : `${name} added`)) onSaved();
  }
  return (
    <Dialog
      wide
      title={existing ? `Edit ${existing}` : `Add ${prettyCompanionType(c.type)}`}
      onClose={onClose}
      onSubmit={submit}
      footer={
        <>
          <Button onClick={onClose}>Cancel</Button>
          <Button type="submit" tone="primary" busy={busy !== ""} disabled={!name || clash || lines > 0}>
            {existing ? "Save service" : "Add service"}
          </Button>
        </>
      }
    >
      <div class="form">
        <Field label="Name" error={clash ? "A service with this name exists." : undefined} hint={existing ? "The name identifies the service and stays." : "Your app reaches the service under this name."}>
          <Input value={c.name ?? ""} onInput={(v) => set({ name: v })} disabled={Boolean(existing)} required />
        </Field>
        <Field label="Type">
          <Select value={c.type ?? "custom"} options={KINDS.map(({ kind }) => ({ value: kind, label: prettyCompanionType(kind) }))} onChange={(type) => set({ type })} />
        </Field>
        {!own && (
          <Field label="Version">
            <Input value={c.version ?? ""} onInput={(version) => set({ version })} />
          </Field>
        )}
        {c.type === "relaydb" && (
          <Field label="Size">
            <Select value={c.profile ?? "auto"} options={PROFILES} onChange={(profile) => set({ profile: profile as CompanionConfig["profile"] })} />
          </Field>
        )}
        <Field label="Image" hint={own ? undefined : "Leave empty for the image that matches the type and version."}>
          <Input class="mono" value={c.image ?? ""} onInput={(image) => set({ image })} required={own} />
        </Field>
        <Field label="Command" hint="Leave empty for the image's own command.">
          <Input class="mono" value={c.command ?? ""} onInput={(command) => set({ command })} />
        </Field>
        <Field label="Port in the container">
          <NumberInput value={c.port} onInput={(port) => set({ port })} placeholder="None" />
        </Field>
        <Field label="Port on the server" hint="Leave empty to keep the service private.">
          <NumberInput value={c.host_port} onInput={(host_port) => set({ host_port })} placeholder="Not published" />
        </Field>
      </div>
      <Segmented
        showLabel
        label="When the lane runs"
        value={c.stopped ? "off" : "on"}
        onChange={(v) => set({ stopped: v === "off" })}
        options={[
          { value: "on", label: "Run with the app" },
          { value: "off", label: "Keep off", hint: "The service stays configured but does not run." },
        ]}
      />
      <Field label="Environment variables" error={lines ? "Write each line as NAME=value." : undefined}>
        <TextArea value={env} onInput={setEnv} placeholder={"NAME=value"} />
      </Field>
      <Field label="Volumes" hint="One per line: path on the server, colon, path in the container.">
        <TextArea rows={2} value={volumes} onInput={setVolumes} placeholder="/srv/data:/data" />
      </Field>
      <Field label="Health check command" hint="Relay runs this in the container. Leave empty for the type's own check.">
        <Input class="mono" value={c.health?.test ?? ""} onInput={(test) => set({ health: { ...c.health, test } })} placeholder="redis-cli ping" />
      </Field>
      {existing && <Note>Saving restarts the service when its configuration changed.</Note>}
    </Dialog>
  );
}
