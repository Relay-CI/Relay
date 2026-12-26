import type { ComponentChildren } from "preact";
import { useEffect, useRef, useState } from "preact/hooks";
import {
  Activity, ArrowLeft, Blocks, Boxes, ChartLine, ChevronsUpDown, Contrast, Cpu, Database, Eraser, GitPullRequest, Globe, KeyRound, LayoutGrid, Lock, LogOut, Menu as MenuIcon, Moon, Palette as PaletteIcon, Plus, RefreshCw, Rocket, Route, ScrollText, Search, Settings, SlidersHorizontal, Split, Sun, TrainTrack, Users, History,
} from "lucide-preact";
import type { LucideIcon } from "lucide-preact";
import { errorText } from "../lib/api.ts";
import { Link, navigate, useLocation } from "../lib/router.tsx";
import { isActive, lanesOf, projectFromPath, projectPath, refresh, signOut, useProject, useRememberSelection, useRole, useStore, type ProjectContext } from "../lib/store.ts";
import { setColorMode, useTheme, type ColorMode } from "../lib/theme.ts";
import { laneName } from "../lib/format.ts";
import { Brand } from "../ui/brand.tsx";
import { Button, IconButton, Input, Menu, moveFocus, toast, usePopover } from "../ui/kit.tsx";
import { CreateLane, DeployDialog, laneState } from "./lane.tsx";
import { Palette, type Command } from "./palette.tsx";

interface NavItem {
  page: string;
  label: string;
  icon: LucideIcon;
}

export const PROJECT_NAV: NavItem[][] = [
  [
    { page: "", label: "Overview", icon: TrainTrack },
    { page: "deployments", label: "Deployments", icon: Rocket },
    { page: "logs", label: "Logs", icon: ScrollText },
    { page: "analytics", label: "Analytics", icon: ChartLine },
    { page: "variants", label: "Variants", icon: Split },
  ],
  [
    { page: "lanes", label: "Lanes", icon: Route },
    { page: "services", label: "Services", icon: Database },
    { page: "secrets", label: "Secrets", icon: KeyRound },
    { page: "resources", label: "Resources", icon: Cpu },
    { page: "github", label: "GitHub", icon: GitPullRequest },
    { page: "settings", label: "Settings", icon: Settings },
  ],
];

export const SERVER_NAV: NavItem[][] = [
  [
    { page: "", label: "Operations", icon: Activity },
    { page: "domains", label: "Domains", icon: Globe },
    { page: "hosts", label: "Host rules", icon: Boxes },
    { page: "security", label: "Security", icon: Lock },
    { page: "cleanup", label: "Cleanup", icon: Eraser },
    { page: "runtime", label: "Runtime", icon: SlidersHorizontal },
  ],
  [
    { page: "users", label: "Users", icon: Users },
    { page: "audit", label: "Audit log", icon: History },
    { page: "plugins", label: "Plugins", icon: Blocks },
  ],
];

const MODE_ICON = { dark: Moon, light: Sun, system: Contrast };

export function Shell({ children }: { children: ComponentChildren }) {
  const { path, search } = useLocation();
  const { connected, loaded, projects, deploys, session } = useStore();
  const { isOwner, canCreate, role } = useRole();
  const ctx = useProject();
  const { mode } = useTheme();
  useRememberSelection(ctx);
  const [drawer, setDrawer] = useState(false);
  const [dialog, setDialog] = useState<"palette" | "project" | "lane" | "deploy" | "">("");
  const inServer = path.startsWith("/server");
  const { project, lane, lanes, canDeploy } = ctx;
  // Until the projects arrive, the address already says which one this is.
  const named = project?.name ?? (loaded ? "" : projectFromPath(path));
  const [env, ...branch] = (search.get("lane") ?? "").split("/");
  const asked = env && branch.length ? { app: named, env, branch: branch.join("/") } : undefined;
  const back = projects.find((p) => p.name === lastName.current)?.name ?? projects[0]?.name;
  if (project) lastName.current = project.name;

  useEffect(() => setDrawer(false), [path]);
  useEffect(() => {
    const onKey = (event: KeyboardEvent) => {
      if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === "k") {
        event.preventDefault();
        setDialog((old) => (old === "palette" ? "" : old || "palette"));
      } else if (event.key === "Escape") setDrawer(false);
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, []);

  const leave = async () => {
    await signOut();
    void navigate("/", { replace: true, force: true });
  };
  const nextMode: ColorMode = mode === "dark" ? "light" : mode === "light" ? "system" : "dark";

  function commands(): Command[] {
    const out: Command[] = [];
    if (project && lane) {
      if (canDeploy) out.push({ label: `Deploy ${laneName(lane)}`, kind: "Action", icon: Rocket, run: () => setDialog("deploy") });
      for (const item of PROJECT_NAV.flat()) out.push({ label: item.label, kind: project.name, icon: item.icon, run: () => void navigate(projectPath(project.name, item.page, lane)) });
      for (const l of lanes) out.push({ label: laneName(l), kind: "Lane", icon: Route, run: () => void navigate(projectPath(project.name, "", l)) });
      if (canCreate) out.push({ label: "New lane", kind: "Action", icon: Plus, run: () => setDialog("lane") });
    }
    for (const p of projects) if (p !== project) out.push({ label: p.name, kind: "Project", icon: LayoutGrid, run: () => void navigate(projectPath(p.name)) });
    if (canCreate) out.push({ label: "New project", kind: "Action", icon: Plus, run: () => setDialog("project") });
    out.push({ label: "All projects", kind: "Page", icon: LayoutGrid, run: () => void navigate("/projects") });
    if (isOwner) for (const item of SERVER_NAV.flat()) out.push({ label: item.label, kind: "Server", icon: item.icon, run: () => void navigate(`/server${item.page ? `/${item.page}` : ""}`) });
    out.push({ label: "Appearance", kind: "Page", icon: PaletteIcon, run: () => void navigate("/appearance") });
    for (const m of ["dark", "light", "system"] as const) out.push({ label: `Colour mode: ${m}`, kind: "Action", icon: MODE_ICON[m], run: () => setColorMode(m) });
    out.push({ label: "Sign out", kind: "Action", icon: LogOut, run: () => void leave() });
    return out;
  }

  const user = session?.user;
  const active = deploys.filter((d) => d.app === project?.name && isActive(d)).length;
  return (
    <div class="shell">
      <div class="mobile-bar">
        <IconButton label="Open navigation" aria-expanded={drawer} onClick={() => setDrawer(true)}>
          <MenuIcon size={18} />
        </IconButton>
        {projects.length > 0 ? <Switcher name={named} ctx={ctx} canCreate={canCreate} onCreate={() => setDialog("project")} /> : <Brand to="/projects" />}
        <IconButton label="Search" onClick={() => setDialog("palette")}>
          <Search size={17} />
        </IconButton>
      </div>
      {drawer && <button type="button" class="scrim" aria-label="Close navigation" onClick={() => setDrawer(false)} />}
      <aside class={drawer ? "side side-open" : "side"}>
        <div class="side-top">
          <Brand to="/projects" />
          <IconButton label="Search and run commands (Ctrl K)" onClick={() => setDialog("palette")}>
            <Search size={16} />
          </IconButton>
        </div>
        {inServer ? (
          <Link class="back" to={back ? projectPath(back) : "/projects"}>
            <ArrowLeft size={16} />
            {back ?? "Projects"}
          </Link>
        ) : (
          <Switcher name={named} ctx={ctx} canCreate={canCreate} onCreate={() => setDialog("project")} />
        )}
        {inServer ? (
          <Nav label="Server" groups={SERVER_NAV} path={path} root="/server" href={(page) => `/server${page ? `/${page}` : ""}`} />
        ) : named ? (
          <Nav label={named} groups={PROJECT_NAV} path={path} root={`/p/${encodeURIComponent(named)}`} href={(page) => projectPath(named, page, lane ?? asked)} counts={{ deployments: active }} />
        ) : (
          <nav class="nav" aria-label="Projects">
            {projects.map((p) => (
              <Link key={p.name} to={projectPath(p.name)}>
                <LayoutGrid size={16} />
                {p.name}
              </Link>
            ))}
          </nav>
        )}
        <div class="side-foot">
          {isOwner && !inServer && (
            <Link to="/server">
              <SlidersHorizontal size={16} />
              Server
            </Link>
          )}
          <Link to="/appearance" aria-current={path === "/appearance" ? "page" : undefined}>
            <PaletteIcon size={16} />
            Appearance
          </Link>
          <Menu
            label="Account"
            class="me"
            align="start"
            items={[
              { label: `Colour mode: ${mode}`, hint: `Switch to ${nextMode}`, icon: <Contrast size={15} />, onSelect: () => setColorMode(nextMode) },
              { label: "Sign out", icon: <LogOut size={15} />, onSelect: () => void leave() },
            ]}
          >
            <i class="avatar" style={{ fontStyle: "normal" }}>{(user?.username ?? "R").slice(0, 2)}</i>
            <span>
              <b class="clip">{user?.username ?? "Relay token"}</b>
              <small>{role}</small>
            </span>
          </Menu>
        </div>
      </aside>
      <div class="stage">
        <div class="strip">
          {project ? <LaneTabs ctx={ctx} path={path} /> : <div class="lanes" />}
          <div class="strip-tools">
            {project && canCreate && (
              <IconButton label="New lane" class="hide-small" onClick={() => setDialog("lane")}>
                <Plus size={16} />
              </IconButton>
            )}
            <span class="live" title={connected ? "Changes appear here as they happen" : loaded ? "Reconnecting to the server" : "Connecting to the server"}>
              <i class={`dot-only tone-${connected ? "ok" : "warn"}`} />
              <span>{connected ? "Live" : loaded ? "Reconnecting" : "Connecting"}</span>
            </span>
            <Refresh />
            {project && lane && canDeploy && (
              <Button small icon={<Rocket size={14} />} onClick={() => setDialog("deploy")}>
                Deploy
              </Button>
            )}
          </div>
        </div>
        <main id="main" class="sheet" tabIndex={-1}>
          {children}
        </main>
      </div>
      {dialog === "palette" && <Palette commands={commands()} onClose={() => setDialog("")} />}
      {dialog === "project" && <CreateLane onClose={() => setDialog("")} />}
      {dialog === "lane" && project && <CreateLane project={project.name} onClose={() => setDialog("")} />}
      {dialog === "deploy" && lane && <DeployDialog lane={lane} lanes={lanes} onClose={() => setDialog("")} />}
    </div>
  );
}

// The project to go back to from the server pages.
const lastName = { current: "" };

function Refresh() {
  const [busy, setBusy] = useState(false);
  return (
    <IconButton
      label="Refresh"
      class="hide-small"
      disabled={busy}
      onClick={() => {
        setBusy(true);
        refresh()
          .catch((err) => toast(errorText(err), "danger"))
          .finally(() => setBusy(false));
      }}
    >
      <RefreshCw size={15} />
    </IconButton>
  );
}

function Nav({ label, groups, path, root, href, counts = {} }: { label: string; groups: NavItem[][]; path: string; root: string; href: (page: string) => string; counts?: Record<string, number> }) {
  const here = decodeURI(path).slice(decodeURI(root).length + 1).split("/")[0];
  return (
    <nav class="nav" aria-label={label}>
      {groups.map((group, i) => (
        <>
          {i > 0 && <hr />}
          {group.map(({ page, label: text, icon: Icon }) => (
            <Link key={page} to={href(page)} aria-current={here === page && path.startsWith(root.split("/").slice(0, 2).join("/")) ? "page" : undefined}>
              <Icon size={16} />
              {text}
              {counts[page] ? <em aria-label={`${counts[page]} in progress`}>{counts[page]}</em> : null}
            </Link>
          ))}
        </>
      ))}
    </nav>
  );
}

function LaneTabs({ ctx, path }: { ctx: ProjectContext; path: string }) {
  const box = useRef<HTMLElement>(null);
  const { project, lanes, lane } = ctx;
  // One deployment belongs to one lane, so switching lanes goes to the list.
  const page = path.split("/").slice(3).join("/").replace(/^deployments\/.+/, "deployments");
  useEffect(() => {
    box.current?.querySelector("[aria-current]")?.scrollIntoView({ block: "nearest", inline: "nearest" });
  }, [lane?.env, lane?.branch, project?.name]);
  return (
    <nav ref={box} class="lanes" aria-label="Lanes">
      {lanes.map((l) => {
        const { tone, label } = laneState(l);
        return (
          <Link key={laneName(l)} class="lane-tab" to={projectPath(project!.name, page, l)} aria-current={l === lane ? "true" : undefined} title={`${laneName(l)}: ${label}`}>
            <i class={`dot-only tone-${tone}`} />
            <span class="clip">{laneName(l)}</span>
            <span class="sr-only">{label}</span>
            {l.stopped && <small>stopped</small>}
          </Link>
        );
      })}
    </nav>
  );
}

function Switcher({ name, ctx, canCreate, onCreate }: { name: string; ctx: ProjectContext; canCreate: boolean; onCreate: () => void }) {
  const { projects, deploys } = useStore();
  const [query, setQuery] = useState("");
  const { open, trigger, panel, toggle, close } = usePopover("start");
  const shown = projects.filter((p) => p.name.toLowerCase().includes(query.trim().toLowerCase()));
  useEffect(() => {
    if (open) panel.current?.querySelector("input")?.focus();
    else setQuery("");
  }, [open]);
  return (
    <>
      <button ref={trigger} type="button" class="switcher" aria-haspopup="dialog" aria-expanded={open} aria-label={`Project: ${name || "none"}. Switch project`} onClick={toggle}>
        <b class="clip">{name || "Choose a project"}</b>
        <ChevronsUpDown size={15} />
      </button>
      <div ref={panel} popover="auto" class="menu project-menu" role="dialog" aria-label="Projects" onKeyDown={moveFocus}>
        <Input
          type="search"
          aria-label="Find a project"
          placeholder="Find a project"
          value={query}
          onInput={setQuery}
          onKeyDown={(e) => {
            if (e.key === "Enter" && shown[0]) {
              close();
              void navigate(projectPath(shown[0].name));
            }
          }}
        />
        {shown.map((p) => {
          const lanes = lanesOf(p, deploys);
          const worst = lanes.map(laneState).sort((a, b) => RANK[b.tone] - RANK[a.tone])[0];
          return (
            <Link key={p.name} to={projectPath(p.name)} aria-current={p === ctx.project ? "true" : undefined} onClick={close}>
              <i class={`dot-only tone-${worst?.tone ?? "idle"}`} />
              <span class="name clip">{p.name}</span>
              <small>{lanes.length === 1 ? "1 lane" : `${lanes.length} lanes`}</small>
            </Link>
          );
        })}
        {!shown.length && <p class="quiet" style={{ padding: "8px 10px" }}>No project matches.</p>}
        <hr />
        <Link to="/projects" onClick={close}>
          <LayoutGrid size={15} />
          All projects
        </Link>
        {canCreate && (
          <button
            type="button"
            onClick={() => {
              close();
              onCreate();
            }}
          >
            <Plus size={15} />
            New project
          </button>
        )}
      </div>
    </>
  );
}

const RANK = { idle: 0, ok: 1, busy: 2, warn: 3, danger: 4 };

