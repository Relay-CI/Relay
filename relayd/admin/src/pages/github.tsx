import type { ComponentChildren } from "preact";
import { useEffect, useState } from "preact/hooks";
import { ExternalLink } from "lucide-preact";
import {
  abortRollout, connectGitHub, connectGitHubProject, disconnectGitHub, disconnectGitHubProject, getGitHubApp, getGitHubConnection, getGitHubProjects, getGitHubRepositories, rollback, startGitHubAppInstall, startGitHubAppManifest,
  type GitHubAppStatus, type GitHubConnection, type GitHubProject,
} from "../lib/api.ts";
import { ago, formatCommitSHA } from "../lib/format.ts";
import { useQuery } from "../lib/query.ts";
import { Link, setSearch, useLocation } from "../lib/router.tsx";
import { projectPath, refresh } from "../lib/store.ts";
import { Button, Code, Facts, Field, Input, LinkButton, LoadError, Note, Page, Section, Select, Skeleton, Status, confirm, deployTone, toast, useAction, type Tone } from "../ui/kit.tsx";
import { WithLane, type LaneContext } from "../ui/lane-page.tsx";

export default function GitHub() {
  return <WithLane title="GitHub">{(ctx) => <Workflow key={ctx.project.name} ctx={ctx} />}</WithLane>;
}

function Workflow({ ctx }: { ctx: LaneContext }) {
  const { project, isOwner } = ctx;
  const { search } = useLocation();
  const connection = useQuery("github/connection", getGitHubConnection, { poll: 5000 });
  const app = useQuery("github/app", getGitHubApp, { poll: 5000 });
  const links = useQuery(`github/projects/${project.name}`, () => getGitHubProjects(project.name), { poll: 5000 });
  const link = links.data?.[0];
  const connected = Boolean(connection.data?.connected);
  const registered = Boolean(app.data?.registered);
  const repos = useQuery(isOwner && links.data && !link && (connected || registered) ? "github/repositories" : null, getGitHubRepositories);
  const returned = search.get("github");

  useEffect(() => {
    if (!returned) return;
    toast(returned === "registered" ? "GitHub App created. Install it on your repositories next." : "GitHub App installed. Choose a repository.");
    setSearch({ github: null });
  }, [returned]);

  const error = connection.error ?? app.error ?? links.error;
  const loading = connection.loading || app.loading || links.loading;
  const ready = connected || (registered && Boolean(repos.data?.length));
  return (
    <Page
      title="GitHub"
      intro="Every push to a branch gets its own preview address. Merging to the production branch deploys to production."
      actions={
        !loading && (
          <Status tone={registered || connected ? "ok" : "idle"}>{registered ? (app.data!.app_name ?? app.data!.app_slug ?? "GitHub App") : connected ? `Token of ${connection.data!.login}` : "Not connected"}</Status>
        )
      }
    >
      {error && <LoadError what="the GitHub connection" error={error} retry={() => Promise.all([connection.refresh(), app.refresh(), links.refresh()])} />}
      {loading && <Skeleton rows={6} />}
      {connection.data && !connection.data.secret_key_configured && (
        <Note tone="warn" title="Set a secret key first" action={isOwner && <LinkButton small to="/server/security">Open Security</LinkButton>}>
          Relay encrypts GitHub credentials with it. Connecting is possible once a key is set.
        </Note>
      )}
      {!loading && connection.data && app.data && links.data && (
        link ? (
          <Linked link={link} ctx={ctx} reload={links.refresh} />
        ) : ready ? (
          <LinkRepo ctx={ctx} repos={repos} webhook={app.data.webhook_url || connection.data.webhook_url} reload={links.refresh} />
        ) : registered && repos.loading ? (
          <Skeleton />
        ) : (
          <Connect app={app.data} connection={connection.data} isOwner={isOwner} repoError={repos.error} reload={() => Promise.all([connection.refresh(), repos.refresh()])} />
        )
      )}
      {connected && !registered && isOwner && !link && <Disconnect reload={connection.refresh} />}
    </Page>
  );
}

function Connect({ app, connection, isOwner, repoError, reload }: { app: GitHubAppStatus; connection: GitHubConnection; isOwner: boolean; repoError?: string; reload: () => Promise<unknown> }) {
  const [organization, setOrganization] = useState("");
  const [token, setToken] = useState("");
  const { busy, run } = useAction();
  const blocked = !isOwner || !connection.secret_key_configured;
  const register = () =>
    run("register", async () => {
      const start = await startGitHubAppManifest(organization.trim());
      // GitHub takes the app's description only as a form post.
      const form = document.createElement("form");
      form.method = "POST";
      form.action = `${start.action}?state=${encodeURIComponent(start.state)}`;
      const field = document.createElement("input");
      field.type = "hidden";
      field.name = "manifest";
      field.value = JSON.stringify(start.manifest);
      form.append(field);
      document.body.append(form);
      form.submit();
    });
  const install = () => run("install", async () => window.location.assign((await startGitHubAppInstall()).install_url));
  return (
    <>
      {app.registered ? (
        <Section title="Choose repositories" intro={`${app.app_name || "Your GitHub App"} exists. Install it on the accounts and repositories this server may deploy.`}>
          {repoError && <Note tone="warn">{repoError}</Note>}
          <div class="actions">
            <Button tone="primary" busy={busy === "install"} disabled={blocked} onClick={() => void install()}>
              Install on GitHub
            </Button>
          </div>
        </Section>
      ) : (
        <Section title="Create a GitHub App" intro="GitHub opens with everything filled in, and you confirm. The app is private and belongs to you.">
          <Field label="Organization" hint="Leave empty to create it under your own account.">
            <Input value={organization} onInput={setOrganization} placeholder="acme" disabled={blocked} style={{ maxWidth: "340px" }} />
          </Field>
          <div class="actions">
            <Button tone="primary" busy={busy === "register"} disabled={blocked} onClick={() => void register()}>
              Create on GitHub
            </Button>
          </div>
        </Section>
      )}
      {!isOwner && <Note>Only an owner can connect GitHub.</Note>}
      <Section title="What Relay may do">
        <Facts
          items={[
            ["Contents", "Read, to fetch your code"],
            ["Checks", "Write, to report deployments on commits"],
            ["Access", "Each token is valid for one hour"],
          ]}
        />
      </Section>
      {!app.registered && (
        <Section title="Or use a personal token" intro="For servers where a GitHub App is not possible. The token needs access to the repository and its webhooks.">
          <form
            class="row"
            style={{ alignItems: "flex-end" }}
            onSubmit={async (e) => {
              e.preventDefault();
              if (await run("token", () => connectGitHub(token.trim()), "GitHub connected. Choose a repository.")) {
                setToken("");
                void reload().catch(() => {});
              }
            }}
          >
            <Field label="Token">
              <Input type="password" autocomplete="new-password" value={token} onInput={setToken} placeholder="github_pat_..." disabled={blocked} style={{ width: "min(340px, 78vw)" }} />
            </Field>
            <Button type="submit" busy={busy === "token"} disabled={blocked || !token.trim()}>
              Connect
            </Button>
          </form>
        </Section>
      )}
    </>
  );
}

function LinkRepo({ ctx: { project, isOwner }, repos, webhook, reload }: { ctx: LaneContext; repos: ReturnType<typeof useQuery<Awaited<ReturnType<typeof getGitHubRepositories>>>>; webhook: string; reload: () => Promise<unknown> }) {
  const list = repos.data ?? [];
  const [choice, setChoice] = useState("");
  const [branch, setBranch] = useState<string | null>(null);
  const { busy, run } = useAction();
  // The repository named like the project is the likely one.
  const repo = list.find((r) => r.full_name === choice) ?? list.find((r) => r.full_name.split("/")[1]?.toLowerCase() === project.name.toLowerCase()) ?? list[0];
  const production = branch ?? repo?.default_branch ?? "main";
  async function connect() {
    if (!repo) return;
    const ok = await run("link", () => connectGitHubProject({ app: project.name, repo_full_name: repo.full_name, production_branch: production.trim() || "main", preview_enabled: true, production_enabled: true }), "Connected. Push a branch to get the first preview.");
    if (!ok) return;
    void reload().catch(() => {});
    void refresh().catch(() => {});
  }
  return (
    <Section title={`Connect ${project.name} to a repository`}>
      {repos.error && <LoadError what="your repositories" error={repos.error} retry={repos.refresh} />}
      {repos.loading && <Skeleton rows={2} />}
      {!isOwner && <Note>Only an owner can connect a repository.</Note>}
      {repos.data && !list.length && <Note>This account has no repositories Relay can use.</Note>}
      {repo && (
        <>
          <div class="form">
            <Field label="Repository">
              <Select
                value={repo.full_name}
                options={list.map((r) => ({ value: r.full_name, label: `${r.full_name}${r.private ? " (private)" : ""}` }))}
                onChange={(value) => {
                  setChoice(value);
                  setBranch(null);
                }}
              />
            </Field>
            <Field label="Production branch" hint="Other branches get previews.">
              <Input value={production} onInput={setBranch} />
            </Field>
          </div>
          <div class="actions">
            <Button tone="primary" busy={busy === "link"} onClick={() => void connect()}>
              Connect repository
            </Button>
          </div>
        </>
      )}
      <p class="quiet">
        Webhook address: <Code>{webhook}</Code>
      </p>
    </Section>
  );
}

function Linked({ link, ctx: { project, isOwner, canDeploy }, reload }: { link: GitHubProject; ctx: LaneContext; reload: () => Promise<unknown> }) {
  const { busy, run } = useAction();
  const { production } = link;
  const monitoring = production.rollout_status === "monitoring";
  const undo = async () => {
    const target = { app: link.app, env: "prod", branch: production.branch };
    if (!(await confirm({ title: "Go back to the previous version?", body: `Relay restores the version of prod/${production.branch} that ran before the last deployment.`, action: "Roll back" }))) return;
    if (await run("undo", () => (monitoring ? abortRollout(target) : rollback(target)), monitoring ? "Rollout stopped. The previous version is live." : "Rollback queued")) {
      void reload().catch(() => {});
      void refresh().catch(() => {});
    }
  };
  const unlink = async () => {
    if (!(await confirm({ title: `Disconnect ${link.repo_full_name}?`, body: "Pushes no longer deploy. Existing lanes and deployments stay.", action: "Disconnect" }))) return;
    if (await run("unlink", () => disconnectGitHubProject(project.name), "Repository disconnected")) void reload().catch(() => {});
  };
  return (
    <>
      <Section
        title={link.repo_full_name}
        actions={
          <>
            <a class="btn btn-plain btn-small" href={link.html_url} target="_blank" rel="noreferrer">
              <span>Open on GitHub</span>
              <ExternalLink size={13} />
            </a>
            {isOwner && (
              <Button small tone="danger" busy={busy === "unlink"} onClick={() => void unlink()}>
                Disconnect
              </Button>
            )}
          </>
        }
      >
        <ol class="steps">
          {stepsOf(link).map((step) => (
            <li key={step.title} class={`tone-${step.tone}`}>
              <i aria-hidden />
              <div>
                <span class="name">{step.title}</span>
                <span class="sub">{step.detail}</span>
              </div>
              {step.link}
            </li>
          ))}
        </ol>
      </Section>
      <Section title="Previews">
        {link.previews?.length ? (
          <ul class="list">
            {link.previews.map((p) => (
              <li key={`${p.branch}/${p.pr_number ?? ""}`}>
                <div class="grow">
                  {p.deploy_id ? (
                    <Link class="name" to={projectPath(p.app, `deployments/${p.deploy_id}`, { env: "preview", branch: p.branch })}>
                      {p.branch}
                    </Link>
                  ) : (
                    <span class="name">{p.branch}</span>
                  )}
                  <span class="sub">
                    {p.pr_number ? `Pull request ${p.pr_number}, ` : ""}
                    {p.head_sha && (
                      <>
                        <code>{formatCommitSHA(p.head_sha)}</code>,{" "}
                      </>
                    )}
                    {ago(p.updated_at)}
                  </span>
                </div>
                <Status tone={deployTone(p.status)}>{p.status}</Status>
                {p.preview_url && (
                  <a class="btn btn-plain btn-small" href={p.preview_url} target="_blank" rel="noreferrer">
                    <span>Open</span>
                    <ExternalLink size={13} />
                  </a>
                )}
              </li>
            ))}
          </ul>
        ) : (
          <p class="quiet">Push any branch except {link.production_branch} and its preview is listed here.</p>
        )}
      </Section>
      <Section
        title="Production"
        actions={
          <>
            {production.url && (
              <a class="btn btn-plain btn-small" href={production.url} target="_blank" rel="noreferrer">
                <span>Open production</span>
                <ExternalLink size={13} />
              </a>
            )}
            <Button small tone="danger" busy={busy === "undo"} disabled={!canDeploy || !production.rollback_available} onClick={() => void undo()}>
              {monitoring ? "Stop rollout" : "Roll back"}
            </Button>
          </>
        }
      >
        <Facts
          items={[
            ["Health", <Status tone={HEALTH[production.health_status] ?? "idle"}>{production.health_status.replaceAll("_", " ")}</Status>],
            ["Details", production.health_detail || "–"],
            ["Branch", link.production_branch],
            ["Rollback", production.rollback_available ? "The previous version is ready" : "Possible after the second successful deployment"],
            ["Connection", link.auth_mode === "app" ? `GitHub App, installation ${link.installation_id}` : `Webhook ${link.webhook_id}`],
            ["Last event", link.last_event ? `${link.last_event.event}: ${link.last_event.outcome.replaceAll("_", " ")}, ${ago(link.last_event.received_at)}` : "None received"],
            ["Webhook", <Code>{link.webhook_url}</Code>],
          ]}
        />
      </Section>
    </>
  );
}

const HEALTH: Record<string, Tone> = { healthy: "ok", unhealthy: "danger", deploying: "busy" };

function stepsOf(link: GitHubProject): { title: string; detail: string; tone: Tone; link?: ComponentChildren }[] {
  const preview = link.previews?.[0];
  const { production } = link;
  const merged = Boolean(production.deploy_id) || link.last_event?.outcome === "merged_waiting_for_production_push";
  return [
    { title: "Connected", detail: `Relay receives pushes from ${link.repo_full_name}`, tone: "ok" },
    { title: "Branch pushed", detail: preview ? `${preview.branch}${preview.head_sha ? ` at ${formatCommitSHA(preview.head_sha)}` : ""}` : `Waiting for a push to any branch except ${link.production_branch}`, tone: preview ? "ok" : "idle" },
    {
      title: "Preview online",
      detail: !preview ? "Starts with the first push" : preview.status === "failed" ? "The preview failed to deploy" : preview.preview_url && preview.status === "success" ? "Its address is on the commit" : "Building and checking",
      tone: !preview ? "idle" : preview.status === "failed" ? "danger" : preview.preview_url && preview.status === "success" ? "ok" : "busy",
      link: preview?.preview_url ? (
        <a href={preview.preview_url} target="_blank" rel="noreferrer">
          Open preview
        </a>
      ) : undefined,
    },
    { title: "Merged", detail: merged ? `Into ${link.production_branch}` : `Waiting for a merge into ${link.production_branch}`, tone: merged ? "ok" : "idle" },
    {
      title: "Production deployed",
      detail: production.deploy_id ? `${production.deploy_status ?? "queued"} on ${production.branch}` : "Starts after the merge",
      tone: production.deploy_status === "failed" ? "danger" : production.deploy_status === "success" ? "ok" : production.deploy_id ? "busy" : "idle",
      link: production.deploy_id ? <Link to={projectPath(link.app, `deployments/${production.deploy_id}`, { env: "prod", branch: production.branch })}>Deployment</Link> : undefined,
    },
    { title: "Health checked", detail: production.health_detail || "Relay watches the new version and can go back", tone: HEALTH[production.health_status] ?? "idle" },
  ];
}

function Disconnect({ reload }: { reload: () => Promise<unknown> }) {
  const { busy, run } = useAction();
  return (
    <div class="actions">
      <Button
        tone="danger"
        busy={busy !== ""}
        onClick={async () => {
          if (!(await confirm({ title: "Disconnect GitHub?", body: "Relay deletes the stored token. Connected projects stop deploying on push.", action: "Disconnect" }))) return;
          if (await run("off", disconnectGitHub, "GitHub disconnected")) void reload().catch(() => {});
        }}
      >
        Disconnect the GitHub token
      </Button>
    </div>
  );
}
