import type { ComponentChildren, JSX } from "preact";
import { useEffect, useRef, useState } from "preact/hooks";
import { X } from "lucide-preact";
import {
  abortRollout, approvePromotion, deleteProject, generateSignedLink, getAppConfig, getPromotions, requestPromotion, saveAppConfig, startApp, stopApp,
  type AppConfig, type AppTarget, type PromotionRecord, type SignedLinkResponse,
} from "../lib/api.ts";
import { ago, engineLabel, formatDateTime, isDirectMode, laneName, modeLabel, normalizeEngineValue } from "../lib/format.ts";
import { changesOf, hostsWithPairs, uniqueHosts } from "../lib/config.ts";
import { prefetch, setQuery, useQuery } from "../lib/query.ts";
import { Link, navigate, setLeaveGuard, useLocation } from "../lib/router.tsx";
import { projectPath, refresh, type Lane } from "../lib/store.ts";
import { isTemporary, laneState, useLaneActions } from "../shell/lane.tsx";
import { Button, Code, CopyButton, Empty, Facts, Field, IconButton, Input, LoadError, Note, NumberInput, Page, Section, Segmented, Select, Skeleton, Status, TextArea, confirm, useAction, useField, type Option, type Tone } from "../ui/kit.tsx";
import { WithLane, type LaneContext } from "../ui/lane-page.tsx";

const SECTIONS: [string, string][] = [
  ["", "Routing"],
  ["access", "Access"],
  ["rollout", "Rollout"],
  ["build", "Build"],
  ["repository", "Repository"],
  ["promotions", "Promotions"],
  ["danger", "Stop and delete"],
];

const keyOf = (t: AppTarget) => `config/${t.app}/${t.env}/${t.branch}`;
const promotionsKey = (t: AppTarget) => `promotions/${t.app}/${t.env}/${t.branch}`;

export function preload(lane: AppTarget) {
  prefetch(keyOf(lane), () => getAppConfig(lane));
}

// Unsaved edits, by lane. They outlive a section change.
const drafts = new Map<string, Partial<AppConfig>>();

export default function Settings() {
  return <WithLane title="Settings">{(ctx) => <LaneSettings key={keyOf(ctx.lane)} ctx={ctx} />}</WithLane>;
}

interface FormProps {
  lane: Lane;
  config: AppConfig;
  saved: AppConfig;
  set: (patch: Partial<AppConfig>) => void;
  disabled: boolean;
}

function LaneSettings({ ctx }: { ctx: LaneContext }) {
  const { lane, project, canDeploy } = ctx;
  const { path } = useLocation();
  const section = path.split("/")[4] ?? "";
  const key = keyOf(lane);
  const query = useQuery(key, () => getAppConfig(lane));
  const [draft, setDraft] = useState<Partial<AppConfig>>(() => drafts.get(key) ?? {});
  const { busy, run } = useAction();
  const actions = useLaneActions();
  const saved = query.data;
  const changes = saved ? changesOf(saved, draft) : {};
  const count = Object.keys(changes).length;
  const dirty = useRef(0);
  dirty.current = count;

  useEffect(() => {
    drafts.set(key, draft);
  }, [draft]);
  useEffect(() => {
    if (!count) return;
    const onUnload = (event: BeforeUnloadEvent) => event.preventDefault();
    window.addEventListener("beforeunload", onUnload);
    return () => window.removeEventListener("beforeunload", onUnload);
  }, [count > 0]);
  useEffect(
    () =>
      setLeaveGuard(async () => {
        if (!dirty.current || document.activeElement?.closest(".subnav")) return true;
        const leave = await confirm({ title: "Leave without saving?", body: `Your changes to ${laneName(lane)} are not saved yet.`, action: "Discard changes", cancel: "Keep editing" });
        if (leave) drafts.delete(key);
        return leave;
      }),
    [key],
  );

  if (!saved) return <Page title="Settings">{query.error ? <LoadError what="settings" error={query.error} retry={query.refresh} /> : <Skeleton rows={8} />}</Page>;

  const config: AppConfig = { ...saved, ...draft };
  const engineChanged = changes.engine !== undefined;
  // A direct lane holds its ports itself, so Relay changes them only while it is stopped.
  const rebinds = !engineChanged && !lane.stopped && (isDirectMode(saved.mode) || isDirectMode(config.mode)) && ["mode", "host_port", "service_port"].some((name) => name in changes);
  const set = (patch: Partial<AppConfig>) => setDraft((old) => ({ ...old, ...patch }));

  async function save(restart: boolean) {
    if (engineChanged) {
      const from = engineLabel(saved!.engine);
      const to = engineLabel(config.engine);
      const ok = await confirm({
        title: `Switch ${laneName(lane)} to ${to}?`,
        body: (
          <>
            <p>
              {!lane.stopped && "Relay stops the lane first. "}No data moves. {from} and {to} keep separate databases and volumes. On {to} the lane uses what {to} already has for it, or starts with empty databases.
            </p>
            <p>
              The {from} data stays in {from}. To take it along, export it before switching and import it afterwards.
            </p>
          </>
        ),
        action: lane.stopped ? `Switch to ${to}` : `Stop and switch to ${to}`,
        tone: "primary",
      });
      if (!ok) return;
    }
    if (rebinds) {
      const ok = await confirm({
        title: `Stop ${laneName(lane)} to change its ports?`,
        body: "Relay stops the lane, saves the change and starts the lane again. Open connections close.",
        action: "Stop, save and start",
        tone: "primary",
      });
      if (!ok) return;
    }
    const ok = await run(restart ? "apply" : "save", async () => {
      // The server only switches a stopped lane.
      if (engineChanged && !lane.stopped) await stopApp(lane);
      if (!rebinds) return void (await saveAppConfig(lane, changes));
      await stopApp(lane);
      try {
        await saveAppConfig(lane, changes);
      } catch (error) {
        // The old settings still hold, so the lane goes back to work with them.
        await startApp(lane).catch(() => {});
        throw error;
      }
    }, restart || rebinds ? undefined : engineChanged ? `Saved. Deploy now to build an image for ${engineLabel(config.engine)}.` : "Saved. The next deployment or restart uses it.");
    if (!ok) return;
    setDraft({});
    drafts.delete(key);
    setQuery(key, { ...saved, ...changes, git_token: undefined, git_token_set: changes.git_token === undefined ? saved!.git_token_set : changes.git_token !== "" });
    void query.refresh().catch(() => {});
    void refresh().catch(() => {});
    if (rebinds) void run("apply", () => startApp(lane), "Saved. The lane is running again.").then(() => refresh().catch(() => {}));
    else if (restart) void actions.restart(lane);
  }

  const form: FormProps = { lane, config, saved, set, disabled: !canDeploy };
  const known = SECTIONS.find(([id]) => id === section);
  return (
    <Page title="Settings" intro={`For ${laneName(lane)} in ${project.name}. Other lanes keep their own settings.`}>
      <nav class="subnav" aria-label="Settings sections">
        {SECTIONS.map(([id, label]) => (
          <Link key={id} to={projectPath(project.name, id ? `settings/${id}` : "settings", lane)} aria-current={id === section ? "page" : undefined}>
            {label}
          </Link>
        ))}
      </nav>
      {!canDeploy && <Note title="You can read these settings but not change them">An owner can give you deploy access to {project.name} in {lane.env}.</Note>}
      {section === "" && <Routing {...form} engineChanged={engineChanged} />}
      {section === "access" && <Access {...form} />}
      {section === "rollout" && <Rollout {...form} />}
      {section === "build" && <Build {...form} />}
      {section === "repository" && <Repository {...form} />}
      {section === "promotions" && <Promotions ctx={ctx} config={config} />}
      {section === "danger" && <Danger ctx={ctx} />}
      {!known && <Empty title="There is no such settings section" />}
      {count > 0 && (
        <div class="savebar" role="region" aria-label="Unsaved changes">
          <span>
            {count === 1 ? "1 unsaved change" : `${count} unsaved changes`}
            {engineChanged && <span class="sub">Changing the engine needs a deployment before the lane can start.</span>}
          </span>
          <div class="actions">
            <Button
              tone="quiet"
              onClick={() => {
                setDraft({});
                drafts.delete(key);
              }}
            >
              Discard
            </Button>
            <Button busy={busy === "save"} disabled={busy !== "" || !canDeploy} onClick={() => void save(false)}>
              {engineChanged ? "Save and switch engine" : rebinds ? "Save and restart" : "Save for later"}
            </Button>
            {!engineChanged && !rebinds && !lane.stopped && (
              <Button tone="primary" busy={busy === "apply"} disabled={busy !== "" || !canDeploy} onClick={() => void save(true)}>
                Save and restart
              </Button>
            )}
          </div>
        </div>
      )}
    </Page>
  );
}

// ── Routing ───────────────────────────────────────────────────────────────

const ENGINES: Option[] = [
  { value: "docker", label: "Docker", hint: "The default. Runs everything Relay offers." },
  { value: "station", label: "Station", hint: "Experimental, for Linux and WSL. Keep Docker for production lanes." },
];
const MODES: Option[] = [
  { value: "port", label: "HTTP", hint: "Relay forwards web traffic to your app." },
  { value: "traefik", label: "Static", hint: "Published on a domain Relay manages. Static sites are detected when you deploy." },
  { value: "", label: "Off", hint: "Deploys only, without a public route. For pipelines and jobs." },
];

function Routing({ lane, config, saved, set, disabled, engineChanged }: FormProps & { engineChanged: boolean }) {
  const engine = normalizeEngineValue(config.engine);
  const direct = isDirectMode(config.mode);
  const modes = isDirectMode(saved.mode) ? [{ value: saved.mode!, label: modeLabel(saved.mode), hint: "Relay publishes this app's own port, or none for a worker. Set in relay.config.json or with the CLI." }, ...MODES] : MODES;
  return (
    <>
      <Section>
        <Segmented showLabel label="Routing" value={config.mode ?? "port"} options={modes} onChange={(mode) => set({ mode })} disabled={disabled} />
        {!direct && (
          <HostsField value={uniqueHosts(config.public_hosts?.length ? config.public_hosts : config.public_host ? [config.public_host] : [])} disabled={disabled} onChange={(hosts) => set({ public_hosts: hosts, public_host: hosts[0] ?? "" })} />
        )}
        <div class="form">
          <Field label="Port in the app" hint="The port your app listens on. Relay passes it as PORT and uses 3000 when empty.">
            <NumberInput value={config.service_port} onInput={(service_port) => set({ service_port })} placeholder="3000" min={0} max={65535} disabled={disabled} />
          </Field>
          <Field label="Port on the server" hint="Leave empty and Relay picks a free one.">
            <NumberInput value={config.host_port} onInput={(host_port) => set({ host_port })} placeholder="Automatic" min={0} max={65535} disabled={disabled} />
          </Field>
        </div>
      </Section>
      <Section title="Engine">
        <Segmented label="Engine" value={engine} options={ENGINES} onChange={(value) => set({ engine: value })} disabled={disabled} />
        {engineChanged && (
          <Note tone="warn" title="Switching does not move your data">
            Docker and Station keep separate databases and volumes. Saving stops the lane. Then deploy to build an image for the new engine. The {engineLabel(saved.engine)} data is there again if you switch back.
          </Note>
        )}
        {engine === "station" && (
          <Note tone="warn" title="Station is experimental">
            {config.traffic_mode === "canary" && <p>Station does not support canary traffic. Choose another policy under Rollout.</p>}
            {config.volumes?.length ? <p>Check the ownership and permissions of the {config.volumes.length} configured folders on the server.</p> : null}
            <p>
              CPU limit: {config.cpu_limit || "none"}. Memory limit: {config.mem_limit || "none"}.
            </p>
          </Note>
        )}
      </Section>
      {isTemporary(lane.env) && !!lane.expires_at && lane.expires_at > 0 && !lane.stopped && <Note>This {lane.env} lane stops by itself on {formatDateTime(new Date(lane.expires_at).toISOString())}. A deployment or restart starts the period again.</Note>}
    </>
  );
}

function HostInput(props: JSX.IntrinsicElements["input"]) {
  return <input {...useField()} {...props} />;
}

function HostsField({ value, onChange, disabled }: { value: string[]; onChange: (hosts: string[]) => void; disabled: boolean }) {
  const [text, setText] = useState("");
  const add = (raw: string) => {
    const hosts = hostsWithPairs(raw);
    if (hosts.length) onChange(uniqueHosts([...value, ...hosts]));
    setText("");
  };
  return (
    <Field label="Domains" hint="Press Enter after each one. Adding example.com also adds www.example.com. The first is used for links.">
      <span class="chips">
        {value.map((host, i) => (
          <span key={host} class="chip">
            <span class="clip">{host}</span>
            {i === 0 && value.length > 1 && <small>First</small>}
            {!disabled && (
              <IconButton
                label={`Remove ${host}`}
                onClick={(e) => {
                  e.preventDefault();
                  onChange(value.filter((h) => h !== host));
                }}
              >
                <X size={12} />
              </IconButton>
            )}
          </span>
        ))}
        <HostInput
          aria-label="Add a domain"
          value={text}
          disabled={disabled}
          placeholder={value.length ? "Add another" : "app.example.com"}
          spellcheck={false}
          autocomplete="off"
          onInput={(e) => setText(e.currentTarget.value)}
          onBlur={() => text.trim() && add(text)}
          onKeyDown={(e) => {
            if ((e.key === "Enter" || e.key === "," || e.key === "Tab") && text.trim()) {
              e.preventDefault();
              add(text);
            } else if (e.key === "Backspace" && !text && value.length) onChange(value.slice(0, -1));
          }}
          onPaste={(e) => {
            const pasted = e.clipboardData?.getData("text") ?? "";
            if (!/[\s,;]/.test(pasted.trim())) return;
            e.preventDefault();
            add(pasted);
          }}
        />
      </span>
    </Field>
  );
}

// ── Access ────────────────────────────────────────────────────────────────

const ACCESS: Option[] = [
  { value: "public", label: "Public", hint: "Anyone with the address can open the app." },
  { value: "relay-login", label: "Relay login", hint: "Visitors sign in with a Relay account first." },
  { value: "signed-link", label: "Signed link", hint: "Only people with a valid link from this page get in." },
  { value: "ip-allowlist", label: "IP allowlist", hint: "Only the addresses listed below get in." },
];

function Access({ lane, config, saved, set, disabled }: FormProps) {
  const policy = config.access_policy || "public";
  return (
    <>
      <Section>
        <Segmented showLabel label="Who can open the app" value={policy} options={ACCESS} onChange={(access_policy) => set({ access_policy })} disabled={disabled} />
        {isDirectMode(config.mode) && policy !== "public" && <Note tone="warn">Relay publishes TCP and UDP ports from public lanes only.</Note>}
        {(policy === "ip-allowlist" || config.ip_allowlist) && (
          <Field label="Allowed addresses" hint={policy === "ip-allowlist" ? "One IP address or CIDR range per line." : "Kept, but only used with the IP allowlist policy."}>
            <TextArea value={config.ip_allowlist ?? ""} onInput={(ip_allowlist) => set({ ip_allowlist })} placeholder={"203.0.113.10\n198.51.100.0/24"} disabled={disabled} />
          </Field>
        )}
      </Section>
      {policy === "signed-link" && <SignedLink lane={lane} ready={saved.access_policy === "signed-link"} disabled={disabled} />}
    </>
  );
}

const LIFETIMES: Option[] = [
  { value: "60", label: "1 hour" },
  { value: "1440", label: "1 day" },
  { value: "4320", label: "3 days" },
  { value: "10080", label: "7 days" },
  { value: "custom", label: "Other" },
];

function SignedLink({ lane, ready, disabled }: { lane: Lane; ready: boolean; disabled: boolean }) {
  const [choice, setChoice] = useState("1440");
  const [minutes, setMinutes] = useState(1440);
  const [link, setLink] = useState<SignedLinkResponse | null>(null);
  const { busy, run } = useAction();
  const valid = minutes >= 1 && minutes <= 10080;
  return (
    <Section title="Share a link" intro="Anyone who has the link can open the app until it runs out.">
      {!ready && <Note tone="warn">Save the signed-link policy first, then create a link.</Note>}
      <div class="form">
        <Field label="Valid for">
          <Select
            value={choice}
            options={LIFETIMES}
            onChange={(value) => {
              setChoice(value);
              if (value !== "custom") setMinutes(Number(value));
            }}
          />
        </Field>
        {choice === "custom" && (
          <Field label="Minutes" error={valid ? undefined : "Between 1 and 10080, which is 7 days."}>
            <NumberInput value={minutes} onInput={setMinutes} min={1} max={10080} />
          </Field>
        )}
      </div>
      <div class="actions">
        <Button busy={busy !== ""} disabled={disabled || !ready || !valid} onClick={() => void run("link", async () => setLink(await generateSignedLink(lane, minutes)))}>
          Create link
        </Button>
      </div>
      {link && (
        <>
          <Code block>{link.url}</Code>
          <p class="quiet">Works until {formatDateTime(new Date(link.expires_at * 1000).toISOString())}.</p>
        </>
      )}
    </Section>
  );
}

// ── Rollout ───────────────────────────────────────────────────────────────

const POLICIES: Option[] = [
  { value: "edge", label: "Blue/green", hint: "The new version starts next to the old one. All traffic moves when it is ready." },
  { value: "session", label: "Rolling", hint: "New visitors get the new version. Existing visitors keep theirs until they leave." },
  { value: "canary", label: "Canary", hint: "A small share of traffic tries the new version first. Relay goes on, or back, by its error rate." },
];

function Rollout({ lane, config, saved, set, disabled }: FormProps) {
  const { busy, run } = useAction();
  const actions = useLaneActions();
  const policy = config.traffic_mode || "edge";
  const status = lane.rollout_status ?? saved.rollout_status;
  const started = lane.rollout_started_at ?? saved.rollout_started_at;
  const share = config.traffic_split_percent || 100;
  const sendAll = async () => {
    if (await run("all", () => saveAppConfig(lane, { traffic_split_percent: 100 }), "All traffic goes to the new version")) {
      set({ traffic_split_percent: 100 });
      setQuery(keyOf(lane), { ...saved, traffic_split_percent: 100 });
      void refresh().catch(() => {});
    }
  };
  const abort = async () => {
    if (!(await confirm({ title: "Stop this rollout?", body: `Traffic of ${laneName(lane)} goes back to the previous version now, without waiting for the check to finish.`, action: "Stop rollout" }))) return;
    if (await run("abort", () => abortRollout(lane), "Traffic is back on the previous version")) void refresh().catch(() => {});
  };
  return (
    <>
      {status && (
        <Note tone={status === "monitoring" ? "busy" : status.includes("fail") || status.includes("roll") || status === "aborted" ? "warn" : "ok"} title={`Current rollout: ${status.replaceAll("_", " ")}`} action={status === "monitoring" && <Button tone="danger" busy={busy === "abort"} disabled={disabled} onClick={() => void abort()}>Stop rollout</Button>}>
          {started ? `Since ${formatDateTime(new Date(started).toISOString())}.` : null}
        </Note>
      )}
      <Section>
        <Segmented
          showLabel
          label="How new versions take over"
          value={policy}
          options={config.engine === "station" ? POLICIES.map((p) => (p.value === "canary" ? { ...p, disabled: true, label: "Canary (Docker only)" } : p)) : POLICIES}
          onChange={(traffic_mode) => set({ traffic_mode, ...(traffic_mode === "canary" && policy !== "canary" ? { traffic_split_percent: 10 } : traffic_mode === "session" ? { traffic_split_percent: 100 } : {}) })}
          disabled={disabled}
        />
        {policy === "session" ? (
          <p class="quiet" style={{ maxWidth: "68ch" }}>
            A visitor counts as gone 3 minutes after their last request. Relay ends the old version after one hour at the latest.
          </p>
        ) : (
          <>
            <div class="form">
              <Field label="Traffic for the new version, %">
                <NumberInput min={1} max={100} value={share} onInput={(v) => set({ traffic_split_percent: v })} disabled={disabled} />
              </Field>
              <Field label="Watch for, seconds" hint="At least 30.">
                <NumberInput min={30} value={config.rollout_assess_seconds ?? 300} onInput={(v) => set({ rollout_assess_seconds: v })} disabled={disabled} />
              </Field>
              <Field label="Go back above, % errors">
                <NumberInput min={1} max={100} value={config.rollout_error_percent ?? 5} onInput={(v) => set({ rollout_error_percent: v })} disabled={disabled} />
              </Field>
              <Field label="Decide after, requests">
                <NumberInput min={1} value={config.rollout_min_requests ?? 25} onInput={(v) => set({ rollout_min_requests: v })} disabled={disabled} />
              </Field>
            </div>
            <p class="quiet" style={{ maxWidth: "68ch" }}>
              The new version gets {share}% of traffic for {config.rollout_assess_seconds || 300} seconds. If more than {config.rollout_error_percent || 5}% of at least {config.rollout_min_requests || 25} requests fail, Relay goes back to the old version.
            </p>
          </>
        )}
        <div class="actions">
          {policy !== "session" && (saved.traffic_split_percent ?? 100) < 100 && (
            <Button busy={busy === "all"} disabled={disabled} onClick={() => void sendAll()}>
              Send all traffic now
            </Button>
          )}
          <Button busy={actions.isBusy(lane)} disabled={disabled} onClick={() => void actions.rollback(lane)}>
            Roll back this lane
          </Button>
        </div>
      </Section>
    </>
  );
}

// ── Build ─────────────────────────────────────────────────────────────────

function Build({ lane, config, set, disabled }: FormProps) {
  return (
    <>
      <Section title="Folders" intro="Relative to the repository. Leave empty and Relay finds them. Monorepos usually need the first one.">
        <div class="form">
          <Field label="Project folder">
            <Input class="mono" value={config.project_root ?? ""} onInput={(project_root) => set({ project_root })} placeholder="apps/api" disabled={disabled} />
          </Field>
          <Field label="Build context">
            <Input class="mono" value={config.build_context ?? ""} onInput={(build_context) => set({ build_context })} placeholder="." disabled={disabled} />
          </Field>
          <Field label="Dockerfile">
            <Input class="mono" value={config.dockerfile ?? ""} onInput={(dockerfile) => set({ dockerfile })} placeholder="apps/api/Dockerfile" disabled={disabled} />
          </Field>
        </div>
      </Section>
      <Section title="Storage" intro="Folders on the server that the app can read and write. Their contents stay across deployments.">
        <VolumesField value={config.volumes ?? []} onChange={(volumes) => set({ volumes })} disabled={disabled} />
      </Section>
      <Section title="CPU and memory">
        <p class="quiet">
          Limits and replicas are on the <Link to={projectPath(lane.app, "resources", lane)}>Resources</Link> page.
        </p>
      </Section>
    </>
  );
}

/** Keeps the text as typed, so a new empty line is not swallowed. */
function VolumesField({ value, onChange, disabled }: { value: string[]; onChange: (v: string[]) => void; disabled: boolean }) {
  const parse = (text: string) => text.split("\n").map((l) => l.trim()).filter(Boolean);
  const [text, setText] = useState(value.join("\n"));
  const shown = parse(text).join("\n") === value.join("\n") ? text : value.join("\n");
  const wrong = value.some((v) => !/.+:\/.+/.test(v));
  return (
    <Field label="Folders" hint="One per line: folder on the server, colon, folder in the app." error={wrong ? "Each line needs both folders, such as /srv/uploads:/app/uploads." : undefined}>
      <TextArea
        value={shown}
        onInput={(next) => {
          setText(next);
          onChange(parse(next));
        }}
        placeholder="/srv/uploads:/app/uploads"
        disabled={disabled}
      />
    </Field>
  );
}

// ── Repository ────────────────────────────────────────────────────────────

function Repository({ lane, config, saved, set, disabled }: FormProps) {
  const clearing = config.git_token === "" && saved.git_token_set;
  return (
    <>
      <Section
        title="Source"
        intro={
          <>
            For deployments from Git. To deploy on every push, use the <Link to={projectPath(lane.app, "github", lane)}>GitHub</Link> page.
          </>
        }
      >
        <Field label="Repository URL">
          <Input class="mono" value={config.repo_url ?? ""} onInput={(repo_url) => set({ repo_url })} placeholder="https://github.com/acme/shop.git" disabled={disabled} />
        </Field>
        <div class="form">
          <Field label="Access token" hint={clearing ? "The stored token is removed when you save." : saved.git_token_set ? "A token is stored. Type a new one to replace it." : "Only for private repositories."}>
            <Input type="password" autocomplete="new-password" value={config.git_token ?? ""} onInput={(value) => set({ git_token: value === "" ? undefined : value })} placeholder={saved.git_token_set && !clearing ? "••••••••" : ""} disabled={disabled} />
          </Field>
          <Field label="Webhook secret" hint="Replaces the server's RELAY_GITHUB_WEBHOOK_SECRET for this lane.">
            <Input type="password" autocomplete="new-password" value={config.webhook_secret ?? ""} onInput={(webhook_secret) => set({ webhook_secret })} disabled={disabled} />
          </Field>
        </div>
        {saved.git_token_set && !disabled && (
          <div class="actions">
            <Button small onClick={() => set({ git_token: clearing ? undefined : "" })}>
              {clearing ? "Keep the stored token" : "Remove the stored token"}
            </Button>
          </div>
        )}
      </Section>
      <Section title="Notifications" intro="Relay posts a message to these addresses when a deployment starts, succeeds or fails. Slack and Discord webhooks work.">
        <Field label="Webhook addresses" hint="One per line.">
          <TextArea value={config.notification_webhooks ?? ""} onInput={(notification_webhooks) => set({ notification_webhooks })} placeholder="https://hooks.slack.com/services/..." disabled={disabled} />
        </Field>
        {saved.notification_signing_secret && (
          <div class="field">
            <span class="field-label">Signing secret</span>
            <span class="row">
              <code>••••••••••••</code>
              <CopyButton value={saved.notification_signing_secret} label="Copy signing secret" />
            </span>
            <span class="field-hint">Your receiver can use it to check that a message came from this server.</span>
          </div>
        )}
      </Section>
    </>
  );
}

// ── Promotions ────────────────────────────────────────────────────────────

const PROMOTION_TONE = (status: string): Tone => (/fail|reject|roll/.test(status) ? "danger" : /pending/.test(status) ? "warn" : /complete|success|healthy|promoted/.test(status) ? "ok" : "busy");

function Promotions({ ctx: { lane, lanes, canDeploy, isOwner }, config }: { ctx: LaneContext; config: AppConfig }) {
  const query = useQuery(promotionsKey(lane), () => getPromotions(lane.app, lane.env, lane.branch), { poll: 10_000 });
  const others = lanes.filter((l) => laneName(l) !== laneName(lane));
  const best = others.find((l) => l.env === "prod" && l.branch === lane.branch) ?? others.find((l) => l.env === "prod") ?? others.find((l) => l.env === "staging" && l.branch === lane.branch) ?? others[0];
  const [choice, setChoice] = useState("");
  const target = others.find((l) => laneName(l) === choice) ?? best;
  const { busy, run } = useAction();
  const list = query.data ?? [];
  const isProd = lane.env === "prod" || lane.env === "production";
  const reload = () => {
    void query.refresh().catch(() => {});
    void refresh().catch(() => {});
  };
  const promote = async () => {
    if (!target) return;
    const ok = await confirm({
      title: isOwner ? `Promote to ${laneName(target)}?` : `Ask to promote to ${laneName(target)}?`,
      body: `The version running in ${laneName(lane)} replaces the one in ${laneName(target)}. Relay watches its health and goes back if it fails.`,
      action: isOwner ? "Promote" : "Send request",
      tone: "primary",
    });
    if (!ok) return;
    if (await run("promote", () => requestPromotion({ app: lane.app, source_env: lane.env, source_branch: lane.branch, target_env: target.env, target_branch: target.branch }), isOwner ? `Promotion to ${laneName(target)} started` : "Request sent. An owner can approve it here.")) reload();
  };
  const approve = async (p: PromotionRecord) => {
    if (await run(p.id, () => approvePromotion(p.id), "Approved. The deployment is queued.")) reload();
  };
  return (
    <>
      {!isProd && (
        <Section title="Promote this version" intro="Moves the image that runs here into another lane, without building it again.">
          {target ? (
            <>
              <div class="row" style={{ alignItems: "flex-end" }}>
                <Field label="To lane">
                  <Select value={laneName(target)} options={others.map((l) => ({ value: laneName(l), label: laneName(l) }))} onChange={setChoice} disabled={!canDeploy} />
                </Field>
                <Button tone="primary" busy={busy === "promote"} disabled={!canDeploy || !lane.latestDeploy} onClick={() => void promote()}>
                  {isOwner ? `Promote to ${laneName(target)}` : "Ask for promotion"}
                </Button>
              </div>
              <Facts
                items={[
                  ["Traffic share", `${config.traffic_split_percent || 100}%`],
                  ["Watched for", `${config.rollout_assess_seconds || 300} seconds`],
                  ["Goes back above", `${config.rollout_error_percent || 5}% errors in ${config.rollout_min_requests || 25} requests`],
                ]}
              />
            </>
          ) : (
            <p class="quiet">Create a second lane, such as prod/main, to promote into it.</p>
          )}
        </Section>
      )}
      <Section title="History">
        {query.error && <LoadError what="promotions" error={query.error} retry={query.refresh} />}
        {query.loading && <Skeleton rows={3} />}
        {query.data && !list.length && <p class="quiet">{isProd ? "Nothing has been promoted into or out of this lane." : "Nothing has been promoted from this lane."}</p>}
        {list.length > 0 && (
          <ul class="list">
            {list.map((p) => (
              <li key={p.id}>
                <div class="grow">
                  <span class="name">
                    {p.source_env}/{p.source_branch} to {p.target_env}/{p.target_branch}
                  </span>
                  <span class="sub">
                    Requested by {p.requested_by || "someone"} {ago(p.requested_at)}
                    {p.approved_by && `, approved by ${p.approved_by}`}
                    {p.health_detail && `. ${p.health_detail}`}
                  </span>
                  {(p.target_deploy_id || p.rollback_deploy_id) && (
                    <span class="sub">
                      {p.target_deploy_id && <Link to={projectPath(p.app, `deployments/${p.target_deploy_id}`, { env: p.target_env, branch: p.target_branch })}>Deployment</Link>}
                      {p.rollback_deploy_id && (
                        <>
                          {" "}
                          <Link to={projectPath(p.app, `deployments/${p.rollback_deploy_id}`, { env: p.target_env, branch: p.target_branch })}>Rollback</Link>
                        </>
                      )}
                    </span>
                  )}
                </div>
                <Status tone={PROMOTION_TONE(p.status)}>
                  {p.status.replaceAll("_", " ")}
                  {p.health_status ? `, ${p.health_status}` : ""}
                </Status>
                {isOwner && p.status === "pending_approval" && (
                  <Button small tone="primary" busy={busy === p.id} onClick={() => void approve(p)}>
                    Approve
                  </Button>
                )}
              </li>
            ))}
          </ul>
        )}
      </Section>
    </>
  );
}

// ── Stop and delete ───────────────────────────────────────────────────────

function Danger({ ctx: { lane, project, lanes, canDeploy, isOwner } }: { ctx: LaneContext }) {
  const actions = useLaneActions();
  const { busy, run } = useAction();
  const state = laneState(lane);
  const removeLane = async () => {
    if (!(await actions.remove(lane))) return;
    drafts.delete(keyOf(lane));
    const next = lanes.find((l) => l !== lane);
    void navigate(next ? projectPath(project.name, "lanes", next) : "/projects", { force: true });
  };
  const removeProject = async () => {
    const ok = await confirm({
      title: `Delete ${project.name}?`,
      body: (
        <p>
          This removes <strong>all {lanes.length} lanes</strong> of {project.name}, with their deployments, workspaces, databases and secrets. You cannot undo it.
        </p>
      ),
      action: "Delete project",
      typed: project.name,
    });
    if (!ok || !(await run("project", () => deleteProject(project.name), `${project.name} deleted`))) return;
    await refresh().catch(() => {});
    void navigate("/projects", { force: true });
  };
  const row = (title: string, text: ComponentChildren, action: ComponentChildren) => (
    <li>
      <div class="grow">
        <span class="name">{title}</span>
        <span class="sub">{text}</span>
      </div>
      {action}
    </li>
  );
  return (
    <>
      <Section title={laneName(lane)} actions={<Status tone={state.tone}>{state.label}</Status>}>
        <ul class="list">
          {lane.stopped
            ? row("Start", lane.engine === "station" ? "The first start can take a few minutes while Station prepares its storage." : "Brings the last version back online.", <Button busy={actions.isBusy(lane)} disabled={!canDeploy} onClick={() => void actions.start(lane)}>Start lane</Button>)
            : row("Stop", "Takes the app offline. Its data and settings stay.", <Button busy={actions.busy.startsWith("stop")} disabled={!canDeploy || actions.busy !== ""} onClick={() => void actions.stop(lane)}>Stop lane</Button>)}
          {row("Restart", "Starts the current version again with the saved settings and secrets.", <Button busy={actions.busy.startsWith("restart")} disabled={!canDeploy || actions.busy !== ""} onClick={() => void actions.restart(lane)}>Restart lane</Button>)}
        </ul>
      </Section>
      <Section title="Delete" tone="danger">
        <ul class="list">
          {row(`Delete ${laneName(lane)}`, "Removes this lane's app, workspace, deployments and settings.", <Button tone="danger" disabled={!canDeploy || actions.busy !== ""} onClick={() => void removeLane()}>Delete lane</Button>)}
          {row(`Delete ${project.name}`, `Removes the project with all ${lanes.length} lanes, databases and secrets.`, <Button tone="danger" busy={busy === "project"} disabled={!isOwner} title={isOwner ? undefined : "Only an owner can delete a project"} onClick={() => void removeProject()}>Delete project</Button>)}
        </ul>
      </Section>
    </>
  );
}

