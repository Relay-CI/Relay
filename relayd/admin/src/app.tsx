import { useEffect, useRef, useState } from "preact/hooks";
import { cliStart, errorText, getDeployById } from "./lib/api.ts";
import { getLocation, navigate, setPrefetcher, useLocation } from "./lib/router.tsx";
import { loadPage, loadedPage, pageFor, warmPages, type PageId } from "./lib/routes.ts";
import { lanesOf, lastProject, loadSession, projectFromPath, projectPath, useStore, getState } from "./lib/store.ts";
import { Gate, GateMessage } from "./shell/gate.tsx";
import { Shell } from "./shell/shell.tsx";
import { Button, Empty, LinkButton, Overlays, Page, Skeleton } from "./ui/kit.tsx";
import { Brand } from "./ui/brand.tsx";

setPrefetcher((to) => {
  const path = to.split("?")[0];
  const id = pageFor(path);
  if (id === "missing") return;
  loadPage(id).then((module) => {
    module.warm?.();
    const { projects, deploys } = getState();
    const project = projects.find((p) => p.name === projectFromPath(path));
    if (!project || !module.preload) return;
    const wanted = new URLSearchParams(to.split("?")[1]).get("lane");
    const lanes = lanesOf(project, deploys);
    const lane = lanes.find((l) => `${l.env}/${l.branch}` === wanted) ?? lanes[0];
    if (lane) module.preload(lane);
  }, () => {});
});

export function App() {
  return (
    <>
      <Screens />
      <Overlays />
    </>
  );
}

function Screens() {
  const { session, sessionError } = useStore();
  const [cli, leaveCLI] = useCLIHandoff(session?.authed ?? false);
  if (!session) {
    return sessionError ? (
      <GateMessage title="Relay is not answering" action={<Button onClick={() => void loadSession()}>Try again</Button>}>
        {sessionError}
      </GateMessage>
    ) : (
      <Splash />
    );
  }
  if (!session.authed) return <Gate session={session} />;
  if (cli === "redirecting") return <GateMessage title="Returning to the Relay CLI">You are signed in as {session.user?.username}. This page hands over to your terminal.</GateMessage>;
  if (cli === "failed") {
    return (
      <GateMessage title="The CLI did not get a sign-in" action={<Button onClick={leaveCLI}>Continue to the dashboard</Button>}>
        Run the login command in your terminal again, or continue here.
      </GateMessage>
    );
  }
  return <Dashboard />;
}

/** `relay login` opens /dashboard/?cli=1&port=N and waits on that port. */
export function cliPort(): number | null {
  const query = new URLSearchParams(window.location.search);
  const port = Number(query.get("port"));
  return query.get("cli") === "1" && Number.isInteger(port) && port > 0 && port < 65536 ? port : null;
}

function useCLIHandoff(authed: boolean): [string, () => void] {
  const [state, setState] = useState("");
  const port = cliPort();
  useEffect(() => {
    if (!authed || port === null) return;
    setState("redirecting");
    cliStart(port).then(
      (res) => (res.cli_redirect ? window.location.assign(res.cli_redirect) : setState("failed")),
      () => setState("failed"),
    );
  }, [authed, port]);
  return [
    state,
    () => {
      void navigate("/", { replace: true });
      setState("");
    },
  ];
}

/** Only visible when the first answer takes longer than a moment. */
function Splash() {
  return (
    <div class="gate-form splash">
      <Brand />
    </div>
  );
}

function Dashboard() {
  const { path } = useLocation();
  const { loaded } = useStore();
  useEffect(warmPages, []);
  useEntryRedirect(path, loaded);
  return (
    <Shell>
      <Outlet path={path} />
    </Shell>
  );
}

/** Sends the bare address, and links made by GitHub, to a real page. */
function useEntryRedirect(path: string, loaded: boolean) {
  const { projects } = useStore();
  const [failed, setFailed] = useState(false);
  useEffect(() => {
    if (path !== "/" || !loaded) return;
    const { search } = getLocation();
    const home = lastProject(projects);
    const go = (to: string) => void navigate(to, { replace: true, force: true });
    const deploy = search.get("deploy");
    if (deploy && !failed) {
      getDeployById(deploy).then(
        (d) => go(projectPath(d.app, `deployments/${d.id}`, d)),
        () => setFailed(true),
      );
    } else if (search.get("github") && home) go(`${projectPath(home, "github")}&github=${search.get("github")}`);
    else go(home ? projectPath(home) : "/projects");
  }, [path, loaded, projects, failed]);
}

function Outlet({ path }: { path: string }) {
  const id = pageFor(path);
  const [, bump] = useState(0);
  const [error, setError] = useState("");
  const shown = useRef<PageId>(id);
  const module = loadedPage(id);
  if (module) shown.current = id;

  useEffect(() => {
    setError("");
    if (loadedPage(id) || id === "missing") return;
    let stale = false;
    loadPage(id).then(
      () => !stale && bump((n) => n + 1),
      (err) => !stale && setError(errorText(err)),
    );
    return () => {
      stale = true;
    };
  }, [id]);

  if (path === "/") return <Waiting />;
  if (id === "missing") {
    return (
      <Page title="Page not found">
        <Empty title="Nothing lives at this address" action={<LinkButton to="/">Open the dashboard</LinkButton>}>
          The link may be old, or the page may have moved.
        </Empty>
      </Page>
    );
  }
  if (error) {
    return (
      <Page title="This page did not load">
        <Empty title="The page could not be fetched" action={<Button onClick={() => window.location.reload()}>Reload</Button>}>
          Relay may have been updated since you opened this tab. Reloading gets the current version.
        </Empty>
      </Page>
    );
  }
  // Until the new page is ready, the one before it stays.
  const Current = (module ?? loadedPage(shown.current))?.default;
  return Current ? <Current key={module ? path.split("/").slice(0, 4).join("/") : "waiting"} /> : <Waiting />;
}

function Waiting() {
  return (
    <div class="page">
      <Skeleton rows={6} />
    </div>
  );
}
