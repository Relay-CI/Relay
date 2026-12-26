import { useEffect, useRef, useState } from "preact/hooks";
import { Plus } from "lucide-preact";
import {
  exportSecrets, getSecretLanes, getServerConfig, getVersion, saveServerConfig,
  type CustomHostRule, type DoctorCheck, type SecretLane, type ServerConfig,
} from "../lib/api.ts";
import { formatBytes, formatDateTime, plural } from "../lib/format.ts";
import { prefetch, setQuery, useQuery } from "../lib/query.ts";
import { Link, setLeaveGuard, useLocation } from "../lib/router.tsx";
import { Button, Checkbox, Code, Empty, Facts, Field, Input, LoadError, Note, NumberInput, Page, Section, Select, Skeleton, Status, TextArea, confirm, toast, useAction, type Tone } from "../ui/kit.tsx";
import { OwnerOnly } from "../ui/owner-page.tsx";

const PAGES: Record<string, { title: string; intro: string; saved: string }> = {
  domains: { title: "Domains", intro: "Addresses for the dashboard and for apps without their own domain.", saved: "Saved. Relay is updating its proxy and certificates." },
  hosts: { title: "Host rules", intro: "Answers for whole domains, before a request reaches any app.", saved: "Saved. The rules are active." },
  security: { title: "Security", intro: "The key that encrypts stored credentials, and an export of your secrets.", saved: "Saved. New credentials and secrets are encrypted with this key." },
  cleanup: { title: "Cleanup", intro: "What Relay removes by itself to free disk space. Set a field to 0 to turn that part off.", saved: "Saved. The next cleanup uses these limits." },
  runtime: { title: "Runtime", intro: "Defaults for every app on this server.", saved: "Saved. New deployments use these settings." },
};

const KEY = "server/config";
type Draft = Partial<ServerConfig>;
export const warm = () => prefetch(KEY, getServerConfig);
interface PartProps {
  config: ServerConfig;
  saved: ServerConfig;
  set: (patch: Draft) => void;
}

export default function Server() {
  const id = useLocation().path.split("/")[2];
  return (
    <OwnerOnly title={PAGES[id].title}>
      <ServerForm key={id} id={id} />
    </OwnerOnly>
  );
}

const clean = (value: unknown) => (typeof value === "string" ? value.trim() : value);

function ServerForm({ id }: { id: string }) {
  const page = PAGES[id];
  const query = useQuery(KEY, getServerConfig);
  const [draft, setDraft] = useState<Draft>({});
  const { busy, run } = useAction();
  const saved = query.data;
  const changed = saved ? Object.entries(draft).filter(([key, value]) => JSON.stringify(clean(value) ?? "") !== JSON.stringify(saved[key] ?? "")) : [];
  const dirty = useRef(false);
  dirty.current = changed.length > 0;

  useEffect(
    () =>
      setLeaveGuard(async () => {
        if (!dirty.current) return true;
        return confirm({ title: "Leave without saving?", body: `Your changes to ${page.title} are not saved yet.`, action: "Discard changes", cancel: "Keep editing" });
      }),
    [],
  );

  async function save() {
    // Only this page's changed fields: the server keeps everything else.
    const payload = Object.fromEntries(changed.map(([key, value]) => [key, clean(value)])) as ServerConfig;
    if (payload.custom_host_rules) payload.custom_host_rules = payload.custom_host_rules.map(tidyRule);
    let next: ServerConfig | undefined;
    if (!(await run("save", async () => (next = await saveServerConfig(payload)), page.saved))) return;
    setQuery(KEY, next);
    setDraft({});
  }

  const props: PartProps | null = saved ? { saved, config: { ...saved, ...draft }, set: (patch) => setDraft((old) => ({ ...old, ...patch })) } : null;
  return (
    <Page title={page.title} intro={page.intro}>
      {query.error && <LoadError what="server settings" error={query.error} retry={query.refresh} />}
      {query.loading && <Skeleton rows={6} />}
      {props && (
        <form
          class="stack"
          style={{ gap: "calc(var(--gap) * 1.7)" }}
          onSubmit={(e) => {
            e.preventDefault();
            if (changed.length) void save();
          }}
        >
          {id === "domains" && <Domains {...props} recheck={query.refresh} />}
          {id === "hosts" && <Hosts {...props} />}
          {id === "security" && <Security {...props} />}
          {id === "cleanup" && <Cleanup {...props} />}
          {id === "runtime" && <Runtime {...props} />}
          {changed.length > 0 && (
            <div class="savebar">
              <span>{plural(changed.length, "unsaved change")}</span>
              <div class="actions">
                <Button tone="quiet" onClick={() => setDraft({})}>
                  Discard
                </Button>
                <Button type="submit" tone="primary" busy={busy !== ""}>
                  Save changes
                </Button>
              </div>
            </div>
          )}
        </form>
      )}
    </Page>
  );
}

// ── Domains ───────────────────────────────────────────────────────────────

const CHECKS: [string, string][] = [
  ["data_dir", "Data folder"],
  ["secret_key", "Secret key"],
  ["docker", "Docker"],
  ["socket", "CLI socket"],
  ["acme", "Certificates"],
  ["dashboard_host", "Dashboard domain"],
  ["base_domain", "App domains"],
  ["caddy_proxy", "Proxy"],
  ["webhook", "Webhook address"],
];
const CHECK_TONE: Record<DoctorCheck["status"], Tone> = { ok: "ok", warn: "warn", error: "danger", info: "idle" };
const CHECK_TEXT: Record<DoctorCheck["status"], string> = { ok: "Fine", warn: "Check", error: "Problem", info: "Info" };

function Domains({ config, saved, set, recheck }: PartProps & { recheck: () => Promise<unknown> }) {
  const { busy, run } = useAction();
  const domain = config.base_domain?.trim() || "example.com";
  const checks = saved.doctor?.checks ?? {};
  return (
    <>
      <Section>
        <div class="form">
          <Field label="App domain" hint={`Apps without their own domain get an address such as my-app-main.${domain}.`}>
            <Input value={config.base_domain ?? ""} onInput={(base_domain) => set({ base_domain })} placeholder="example.com" />
          </Field>
          <Field label="Dashboard domain" hint="Opens this dashboard over HTTPS.">
            <Input value={config.dashboard_host ?? ""} onInput={(dashboard_host) => set({ dashboard_host })} placeholder={`admin.${domain}`} />
          </Field>
        </div>
        <Checkbox checked={config.acme_disabled === "true"} onChange={(on) => set({ acme_disabled: on ? "true" : "" })}>
          Leave port 80 alone
          <span class="sub">Relay normally answers certificate checks there. Turn this on when another program already does.</span>
        </Checkbox>
      </Section>
      <Section
        title="Checks"
        actions={
          <Button small busy={busy !== ""} onClick={() => void run("check", recheck)}>
            Check again
          </Button>
        }
      >
        <ul class="list">
          {CHECKS.filter(([key]) => checks[key]).map(([key, label]) => {
            const check = checks[key];
            return (
              <li key={key} style={{ alignItems: "flex-start" }}>
                <div class="grow">
                  <span class="name">{label}</span>
                  <span class="sub">
                    {check.summary}
                    {check.detail && check.detail !== check.summary && `: ${check.detail}`}
                  </span>
                  {check.hint && check.status !== "ok" && <span class="sub">{check.hint}</span>}
                </div>
                <Status tone={CHECK_TONE[check.status] ?? "idle"}>{CHECK_TEXT[check.status] ?? check.status}</Status>
              </li>
            );
          })}
        </ul>
        {saved.doctor?.managed_example_url && (
          <p class="quiet">
            Example app address: <Code>{saved.doctor.managed_example_url}</Code>
          </p>
        )}
      </Section>
      <Section title="Point a domain at this server">
        <ol class="steps">
          {[
            ["Choose the domains", `One for apps, such as ${domain}, and one for the dashboard, such as admin.${domain}. Save them above.`],
            ["Create two DNS records", `An A record for the dashboard domain, and a wildcard A record for *.${domain}. Both point to this server's public IP address.`],
            ["Open ports 80 and 443", "Browsers and the certificate authority have to reach both."],
            ["Check again", "New DNS records can take a few minutes. After that Relay gets the HTTPS certificates by itself."],
          ].map(([title, text]) => (
            <li key={title} class="tone-idle">
              <i aria-hidden />
              <div>
                <span class="name">{title}</span>
                <span class="sub">{text}</span>
              </div>
            </li>
          ))}
        </ol>
        <p class="quiet" style={{ maxWidth: "68ch" }}>
          Relay runs Caddy as its proxy. It ends HTTPS and forwards each request to the right app. To give one app its own domain, add it in that lane's settings. For redirects and other services, use <Link to="/server/hosts">Host rules</Link>.
        </p>
      </Section>
    </>
  );
}

// ── Host rules ────────────────────────────────────────────────────────────

const ACTIONS: { value: CustomHostRule["action"]; label: string; text: string }[] = [
  { value: "redirect", label: "Redirect", text: "Sends visitors to another address." },
  { value: "reverse_proxy", label: "Forward to a service", text: "Passes requests to another HTTP service, such as Grafana on this server." },
  { value: "static_response", label: "Fixed answer", text: "Returns the same status and text every time." },
  { value: "relay_dashboard", label: "Relay dashboard", text: "Opens this dashboard under one more domain." },
];

function tidyRule({ id: _, ...rule }: CustomHostRule): CustomHostRule {
  const base = { host: rule.host.trim().toLowerCase(), action: rule.action };
  if (rule.action === "redirect") return { ...base, redirect_url: rule.redirect_url?.trim(), redirect_code: rule.redirect_code || 302, preserve_path: rule.preserve_path ?? true };
  if (rule.action === "reverse_proxy") return { ...base, upstream_url: rule.upstream_url?.trim() };
  if (rule.action === "static_response") return { ...base, response_status: rule.response_status || 200, response_body: rule.response_body ?? "", response_content_type: rule.response_content_type?.trim() || "text/plain; charset=utf-8" };
  return base;
}

function Hosts({ config, set }: PartProps) {
  const rules = config.custom_host_rules ?? [];
  const change = (index: number, patch: Partial<CustomHostRule>) => set({ custom_host_rules: rules.map((r, i) => (i === index ? { ...r, ...patch } : r)) });
  const add = (
    <Button icon={<Plus size={15} />} onClick={() => set({ custom_host_rules: [...rules, { host: "", action: "redirect", redirect_url: "", redirect_code: 302, preserve_path: true }] })}>
      Add rule
    </Button>
  );
  if (!rules.length) {
    return (
      <Empty title="No host rules yet" action={add}>
        For example: send old.example.com to a new address, or open Grafana on this server at grafana.example.com.
      </Empty>
    );
  }
  return (
    <>
      {rules.map((rule, i) => {
        const action = ACTIONS.find((a) => a.value === rule.action) ?? ACTIONS[0];
        return (
          <Section
            key={i}
            title={rule.host || "New rule"}
            intro={action.text}
            actions={
              <Button small tone="danger" onClick={() => set({ custom_host_rules: rules.filter((_, at) => at !== i) })}>
                Remove
              </Button>
            }
          >
            <div class="form">
              <Field label="Domain">
                <Input value={rule.host} onInput={(host) => change(i, { host })} placeholder="old.example.com" required />
              </Field>
              <Field label="Action">
                <Select value={rule.action} options={ACTIONS} onChange={(value) => change(i, { action: value as CustomHostRule["action"] })} />
              </Field>
              {rule.action === "redirect" && (
                <>
                  <Field label="New address">
                    <Input value={rule.redirect_url ?? ""} onInput={(redirect_url) => change(i, { redirect_url })} placeholder="https://example.com" required />
                  </Field>
                  <Field label="Type">
                    <Select
                      value={String(rule.redirect_code ?? 302)}
                      onChange={(code) => change(i, { redirect_code: Number(code) })}
                      options={[
                        { value: "301", label: "301 Permanent" },
                        { value: "302", label: "302 Temporary" },
                        { value: "307", label: "307 Temporary, same method" },
                        { value: "308", label: "308 Permanent, same method" },
                      ]}
                    />
                  </Field>
                </>
              )}
              {rule.action === "reverse_proxy" && (
                <Field label="Service address">
                  <Input class="mono" value={rule.upstream_url ?? ""} onInput={(upstream_url) => change(i, { upstream_url })} placeholder="http://127.0.0.1:3001" required />
                </Field>
              )}
              {rule.action === "static_response" && (
                <>
                  <Field label="Status">
                    <NumberInput min={100} max={599} value={rule.response_status ?? 200} onInput={(response_status) => change(i, { response_status })} />
                  </Field>
                  <Field label="Content type">
                    <Input class="mono" value={rule.response_content_type ?? "text/plain; charset=utf-8"} onInput={(response_content_type) => change(i, { response_content_type })} />
                  </Field>
                  <Field label="Text" wide>
                    <TextArea value={rule.response_body ?? ""} onInput={(response_body) => change(i, { response_body })} placeholder="Back soon" />
                  </Field>
                </>
              )}
            </div>
            {rule.action === "redirect" && (
              <Checkbox checked={rule.preserve_path ?? true} onChange={(preserve_path) => change(i, { preserve_path })}>
                Keep the path and query of the request
              </Checkbox>
            )}
          </Section>
        );
      })}
      <div>{add}</div>
    </>
  );
}

// ── Security ──────────────────────────────────────────────────────────────

function Security({ config, saved, set }: PartProps) {
  const value = config.relay_secret_key ?? "";
  const configured = saved.relay_secret_key_configured;
  const generate = () => set({ relay_secret_key: [...crypto.getRandomValues(new Uint8Array(32))].map((b) => b.toString(16).padStart(2, "0")).join("") });
  return (
    <>
      <Section
        title="Secret key"
        intro="Encrypts app secrets, GitHub credentials and webhook secrets on disk."
        actions={<Status tone={configured ? "ok" : "warn"}>{configured ? `Set${saved.relay_secret_key_source ? `, from ${saved.relay_secret_key_source}` : ""}` : "Not set"}</Status>}
      >
        <Field label={configured ? "New key" : "Key"} hint="Stored values can only be read with the key that encrypted them. Relay refuses a change that would lock you out of existing data.">
          <Input class="mono" type={value ? "text" : "password"} autocomplete="new-password" value={value} onInput={(relay_secret_key) => set({ relay_secret_key: relay_secret_key || undefined })} placeholder={configured ? "Leave empty to keep the current key" : ""} />
        </Field>
        <div class="actions">
          <Button onClick={generate}>Generate a key</Button>
        </div>
        {value && <Note tone="warn">Keep a copy of this key somewhere safe before you save. Relay does not show it again.</Note>}
      </Section>
      <SecretExport />
    </>
  );
}

function SecretExport() {
  const query = useQuery<SecretLane[]>("server/secret-lanes", getSecretLanes);
  const [choice, setChoice] = useState("all");
  const { busy, run } = useAction();
  const lanes = query.data ?? [];
  const total = lanes.reduce((sum, l) => sum + l.count, 0);
  const name = (l: SecretLane) => `${l.app}, ${l.env || "all environments"}/${l.branch || "all branches"}`;
  const download = () =>
    run("export", async () => {
      const lane = choice === "all" ? null : lanes[Number(choice)];
      const text = await exportSecrets(lane ?? null);
      const scope = lane ? [lane.app, lane.env, lane.branch].filter(Boolean).join("-") : "all";
      const file = `relay-secrets-${scope.replace(/[^\w.-]+/g, "-")}.env`;
      const url = URL.createObjectURL(new Blob([text], { type: "text/plain" }));
      const link = document.createElement("a");
      link.href = url;
      link.download = file;
      link.click();
      setTimeout(() => URL.revokeObjectURL(url), 1000);
      toast(`Exported to ${file}. Delete the file when you are done.`);
    });
  return (
    <Section title="Export app secrets" intro="Downloads a .env file with the real values, not encrypted. The audit log records each export. To import a lane again, paste its part on the Secrets page.">
      {query.error && <LoadError what="the list of secrets" error={query.error} retry={query.refresh} />}
      {query.data && total === 0 && <p class="quiet">No app has secrets yet.</p>}
      {total > 0 && (
        <div class="row" style={{ alignItems: "flex-end" }}>
          <Field label="Secrets of">
            <Select value={choice} onChange={setChoice} options={[{ value: "all", label: `All apps (${total})` }, ...lanes.map((l, i) => ({ value: String(i), label: `${name(l)} (${l.count})` }))]} />
          </Field>
          <Button busy={busy !== ""} onClick={() => void download()}>
            Export .env
          </Button>
        </div>
      )}
    </Section>
  );
}

// ── Cleanup ───────────────────────────────────────────────────────────────

function Cleanup({ config, set }: PartProps) {
  return (
    <Section>
      <div class="form">
        <Field label="Images to keep per lane" hint="The newest ones stay, so you can roll back. Older ones go after each deployment.">
          <CountInput value={config.image_retention_per_lane ?? 3} onInput={(image_retention_per_lane) => set({ image_retention_per_lane })} />
        </Field>
        <Field label="Remove unused images after, days" hint="Images that no app or container uses any more, such as old base images.">
          <CountInput value={config.unused_image_max_age_days ?? 14} onInput={(unused_image_max_age_days) => set({ unused_image_max_age_days })} />
        </Field>
        <Field label="Keep build logs for, days">
          <CountInput value={config.log_retention_days ?? 30} onInput={(log_retention_days) => set({ log_retention_days })} />
        </Field>
        <Field label="Build cache, GB" hint="More keeps builds fast. A Node or Python app needs several GB to stay warm.">
          <CountInput value={config.build_cache_keep_gb ?? 10} onInput={(build_cache_keep_gb) => set({ build_cache_keep_gb })} />
        </Field>
      </div>
    </Section>
  );
}

/** Unlike NumberInput this shows 0, which means "off" here. */
function CountInput({ value, onInput }: { value: number; onInput: (value: number) => void }) {
  return <Input type="number" inputmode="numeric" min={0} value={value} onInput={(v) => onInput(Math.max(0, parseInt(v, 10) || 0))} />;
}

// ── Runtime ───────────────────────────────────────────────────────────────

const MB = 1024 * 1024;

function Runtime({ config, saved, set }: PartProps) {
  const version = useQuery("server/version", getVersion);
  const v = version.data;
  return (
    <>
      <Section title="App containers" intro="For new deployments. Running apps keep their settings until they restart.">
        <Checkbox checked={config.app_read_only_rootfs ?? false} onChange={(app_read_only_rootfs) => set({ app_read_only_rootfs })}>
          Read-only file system
          <span class="sub">Apps that write files then need a folder on the server, set under Build in the lane's settings.</span>
        </Checkbox>
        <Field label="Run as user" hint="A user ID, or user:group. Leave empty for the image's own user.">
          <Input value={config.app_run_as ?? ""} onInput={(app_run_as) => set({ app_run_as })} placeholder="1000:1000" style={{ maxWidth: "260px" }} />
        </Field>
      </Section>
      <Section title="Deployments">
        <div class="form">
          <Field label="Wait until ready, seconds" hint="A new version that is not ready by then fails.">
            <NumberInput min={1} value={config.rollout_ready_timeout_seconds ?? 60} onInput={(rollout_ready_timeout_seconds) => set({ rollout_ready_timeout_seconds })} />
          </Field>
          <Field label="Keep the old version for, seconds" hint="Lets running requests finish after the switch.">
            <CountInput value={config.rollout_drain_seconds ?? 30} onInput={(rollout_drain_seconds) => set({ rollout_drain_seconds })} />
          </Field>
          <Field label="Builds at the same time" hint="Leave empty to fit this server. Applies after Relay restarts.">
            <Input inputmode="numeric" value={config.max_concurrent_builds ?? ""} onInput={(max_concurrent_builds) => set({ max_concurrent_builds })} placeholder="Automatic" />
          </Field>
          <Field label="Largest upload, MB" hint={`For the files the CLI sends. Now ${formatBytes(saved.max_upload_bytes ?? 0)}.`}>
            <NumberInput min={1} value={Math.round((config.max_upload_bytes ?? 500 * MB) / MB)} onInput={(mb) => set({ max_upload_bytes: mb * MB })} />
          </Field>
        </div>
      </Section>
      <Section title="Other websites" intro="Sites whose pages may call Relay's API from the browser.">
        <Field label="Allowed origins" hint="Separated by commas. A single * allows every site.">
          <Input class="mono" value={config.cors_origins ?? ""} onInput={(cors_origins) => set({ cors_origins })} placeholder="https://app.example.com" />
        </Field>
      </Section>
      <Section title="Certificates">
        <div class="form">
          <Field label="Email" hint="Let's Encrypt writes here before a certificate runs out.">
            <Input type="email" value={config.acme_email ?? ""} onInput={(acme_email) => set({ acme_email })} placeholder="ops@example.com" />
          </Field>
          <Field label="Cloudflare API token" hint={`${saved.cloudflare_api_token_configured ? "A token is stored. Type a new one to replace it. " : ""}For servers behind Cloudflare. Needs a Caddy image with the Cloudflare plugin, set through RELAY_CADDY_IMAGE.`}>
            <Input type="password" autocomplete="new-password" value={config.cloudflare_api_token ?? ""} onInput={(value) => set({ cloudflare_api_token: value || undefined })} placeholder={saved.cloudflare_api_token_configured ? "••••••••" : ""} />
          </Field>
        </div>
      </Section>
      <Section title="This server">
        {version.error && <LoadError what="the version" error={version.error} retry={version.refresh} />}
        {v && (
          <Facts
            items={[
              ["Relay", v.version],
              ["Commit", v.commit ? <Code>{v.commit.slice(0, 12)}</Code> : "–"],
              ["Built", /^\d{4}-/.test(v.build_date ?? "") ? formatDateTime(v.build_date) : v.build_date || "–"],
              ["System", [v.goos, v.goarch].filter(Boolean).join(", ")],
            ]}
          />
        )}
      </Section>
    </>
  );
}
