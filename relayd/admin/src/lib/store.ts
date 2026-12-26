// Session, projects and deployments: one live copy for the whole app, fed by
// /api/events. The last copy is kept for the tab, so a refresh paints at once.
import { useEffect, useMemo, useState } from "preact/hooks";
import {
  getDeploys,
  getProjects,
  getSession,
  logout,
  setUnauthorizedHandler,
  type Deploy,
  type EnvInfo,
  type Project,
  type SessionInfo,
} from "./api.ts";
import { ACTIVE_STATUSES, deployKey } from "./format.ts";
import { clearQueries } from "./query.ts";
import { mergeProjects, withoutSecrets } from "./snapshot.ts";
import { navigate, useLocation } from "./router.tsx";

export interface State {
  session: SessionInfo | null;
  sessionError: string;
  projects: Project[];
  deploys: Deploy[];
  loaded: boolean;
  connected: boolean;
}

const CACHE_KEY = "relay:snapshot";
const PROJECT_KEY = "relay:project";
const laneStorageKey = (project: string) => `relay:lane:${project}`;

function storageGet(store: "localStorage" | "sessionStorage", key: string): string | null {
  try {
    return window[store].getItem(key);
  } catch {
    return null;
  }
}
function storageSet(store: "localStorage" | "sessionStorage", key: string, value: string | null) {
  try {
    if (value === null) window[store].removeItem(key);
    else window[store].setItem(key, value);
  } catch {
    // Storage can be full or blocked. The app works without it.
  }
}

function restore(): State {
  const empty: State = { session: null, sessionError: "", projects: [], deploys: [], loaded: false, connected: false };
  try {
    const saved = JSON.parse(storageGet("sessionStorage", CACHE_KEY) ?? "null");
    if (saved?.session?.authed) return { ...empty, ...saved, loaded: true };
  } catch {
    // An unreadable copy is the same as none.
  }
  return empty;
}

let state = restore();
const listeners = new Set<() => void>();
let saveTimer: ReturnType<typeof setTimeout> | undefined;

function update(patch: Partial<State>) {
  state = { ...state, ...patch };
  for (const fn of [...listeners]) fn();
  clearTimeout(saveTimer);
  saveTimer = setTimeout(() => {
    if (!state.session?.authed || !state.loaded) return;
    const { session, projects, deploys } = state;
    storageSet("sessionStorage", CACHE_KEY, JSON.stringify({ session, projects: withoutSecrets(projects), deploys }));
  }, 400);
}

export function useStore(): State {
  const [value, set] = useState(state);
  useEffect(() => {
    const fn = () => set(state);
    listeners.add(fn);
    fn();
    return () => void listeners.delete(fn);
  }, []);
  return value;
}

export function getState(): State {
  return state;
}

// ── Loading ───────────────────────────────────────────────────────────────

interface Boot {
  session?: Promise<Response>;
  projects?: Promise<Response>;
  deploys?: Promise<Response>;
}
// index.html starts these requests before the scripts arrive.
const boot = ((window as unknown as { __relay?: Boot }).__relay ??= {});

function take<T>(name: keyof Boot, fallback: () => Promise<T>): Promise<T> {
  const early = boot[name];
  delete boot[name];
  if (!early) return fallback();
  return early.then((res) => (res.ok ? (res.json() as Promise<T>) : fallback()), fallback);
}

let refreshing: Promise<void> | null = null;

export function refresh(): Promise<void> {
  refreshing ??= Promise.all([take("projects", getProjects), take("deploys", getDeploys)])
    .then(([projects, deploys]) => update({ projects: mergeProjects(state.projects, projects ?? [], true), deploys: deploys ?? [], loaded: true }))
    .finally(() => {
      refreshing = null;
    });
  return refreshing;
}

export async function loadSession(): Promise<void> {
  try {
    const early = boot.session;
    delete boot.session;
    const session = await getSession(early);
    const before = state.session?.user?.username;
    if (!session.authed || (before && before !== session.user?.username)) forget();
    update({ session, sessionError: "" });
    if (session.authed) {
      connect();
      await refresh();
    }
  } catch (err) {
    update({ sessionError: (err as Error).message });
  }
}

let events: EventSource | null = null;
let detailTimer: ReturnType<typeof setTimeout> | undefined;

function connect() {
  if (events) return;
  const source = new EventSource("/api/events");
  events = source;
  const apply = (event: MessageEvent) => {
    try {
      const data = JSON.parse(event.data) as { projects?: Project[]; deploys?: Deploy[] };
      update({ projects: mergeProjects(state.projects, data.projects ?? [], false), deploys: data.deploys ?? [], loaded: true, connected: true });
      // Events leave out limits, replicas and variants.
      clearTimeout(detailTimer);
      detailTimer = setTimeout(() => void refresh().catch(() => {}), 600);
    } catch {
      // Wait for the next event.
    }
  };
  source.addEventListener("snapshot", apply);
  source.addEventListener("update", apply);
  source.addEventListener("open", () => update({ connected: true }));
  source.addEventListener("error", () => {
    if (events !== source) return;
    update({ connected: false });
    // A closed stream does not say why. Find out whether the session ended.
    getSession()
      .then((session) => {
        if (!session.authed) signedOut();
        else if (source.readyState === EventSource.CLOSED && events === source) {
          events = null;
          setTimeout(connect, 3000);
        }
      })
      .catch(() => {
        if (source.readyState === EventSource.CLOSED && events === source) {
          events = null;
          setTimeout(() => state.session?.authed && connect(), 5000);
        }
      });
  });
}

function forget() {
  events?.close();
  events = null;
  clearTimeout(detailTimer);
  clearTimeout(saveTimer);
  storageSet("sessionStorage", CACHE_KEY, null);
  clearQueries();
  state = { ...state, projects: [], deploys: [], loaded: false, connected: false };
}

function signedOut() {
  if (!state.session?.authed) return;
  forget();
  update({ session: { ...state.session, authed: false, user: undefined } });
}
setUnauthorizedHandler(signedOut);

export async function signOut(): Promise<void> {
  // Leave the dashboard even when the server cannot be reached.
  await logout().catch(() => {});
  signedOut();
}

// ── Selection ─────────────────────────────────────────────────────────────

export interface Lane extends EnvInfo {
  latestDeploy?: Deploy;
}

const ENV_ORDER = ["prod", "staging", "dev", "preview"];

export function lanesOf(project: Project | undefined, deploys: Deploy[]): Lane[] {
  if (!project) return [];
  const latest = new Map<string, Deploy>();
  for (const deploy of deploys) {
    const key = deployKey(deploy.app, deploy.env, deploy.branch);
    if (!latest.has(key)) latest.set(key, deploy);
  }
  const rank = (env: string) => (ENV_ORDER.indexOf(env) + 1 || 99);
  return project.envs
    .map((env) => ({ ...env, app: project.name, latestDeploy: latest.get(deployKey(project.name, env.env, env.branch)) }))
    .sort((a, b) => rank(a.env) - rank(b.env) || a.branch.localeCompare(b.branch));
}

export function lastProject(projects: Project[]): string {
  const saved = storageGet("localStorage", PROJECT_KEY);
  return projects.find((p) => p.name === saved)?.name ?? projects[0]?.name ?? "";
}

export function laneParam(lane: { env: string; branch: string }): string {
  return `${lane.env}/${lane.branch}`;
}

/** Address of a project page. Keeps the lane last used in that project. */
export function projectPath(project: string, page = "", lane?: { env: string; branch: string } | null): string {
  const saved = lane ? laneParam(lane) : storageGet("localStorage", laneStorageKey(project));
  const path = `/p/${encodeURIComponent(project)}${page ? `/${page}` : ""}`;
  return saved ? `${path}?lane=${encodeURIComponent(saved).replaceAll("%2F", "/")}` : path;
}

export interface ProjectContext {
  project: Project | undefined;
  lanes: Lane[];
  lane: Lane | undefined;
  deploys: Deploy[];
  canDeploy: boolean;
  isOwner: boolean;
}

export function projectFromPath(path: string): string {
  const match = path.match(/^\/p\/([^/]+)/);
  try {
    return match ? decodeURIComponent(match[1]) : "";
  } catch {
    return "";
  }
}

const canWrite = (role: string | undefined) => role === "owner" || role === "admin" || role === "deployer";

/** Everything a project page needs, taken from the address and the live data. */
export function useProject(): ProjectContext {
  const { projects, deploys, session } = useStore();
  const { path, search } = useLocation();
  const name = projectFromPath(path);
  const wanted = search.get("lane");
  return useMemo(() => {
    const project = projects.find((p) => p.name === name);
    const lanes = lanesOf(project, deploys);
    const saved = storageGet("localStorage", laneStorageKey(name));
    const lane = lanes.find((l) => laneParam(l) === wanted) ?? lanes.find((l) => laneParam(l) === saved) ?? lanes[0];
    const role = session?.legacy_mode && session.authed ? "owner" : session?.user?.role;
    return {
      project,
      lanes,
      lane,
      deploys: deploys.filter((d) => d.app === name),
      canDeploy: canWrite(lane?.access_role ?? role),
      isOwner: role === "owner",
    };
  }, [projects, deploys, session, name, wanted]);
}

/** Remembers the selection and puts the lane in the address. */
export function useRememberSelection({ project, lane }: ProjectContext) {
  const { path, search } = useLocation();
  const param = lane ? laneParam(lane) : "";
  useEffect(() => {
    if (!project) return;
    storageSet("localStorage", PROJECT_KEY, project.name);
    if (!param) return;
    storageSet("localStorage", laneStorageKey(project.name), param);
    if (search.get("lane") !== param) {
      const next = new URLSearchParams(search);
      next.set("lane", param);
      void navigate(`${path}?${next.toString().replaceAll("%2F", "/")}`, { replace: true, force: true });
    }
  }, [project?.name, param, path, search]);
}

export function useRole() {
  const { session } = useStore();
  const role = session?.legacy_mode && session.authed ? "owner" : (session?.user?.role ?? "");
  return { role, isOwner: role === "owner", canCreate: canWrite(role) };
}

export function isActive(deploy: Deploy | undefined): boolean {
  return Boolean(deploy && ACTIVE_STATUSES.has(deploy.status));
}
