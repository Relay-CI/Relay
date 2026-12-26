import type { ComponentChildren } from "preact";
import { projectFromPath, useProject, useStore, type Lane, type ProjectContext } from "../lib/store.ts";
import { getLocation } from "../lib/router.tsx";
import type { Project } from "../lib/api.ts";
import { Empty, LinkButton, Page, Skeleton } from "./kit.tsx";

export interface LaneContext extends ProjectContext {
  project: Project;
  lane: Lane;
}

/** For pages about one lane: waits for the data and covers "no such project". */
export function WithLane({ title, children }: { title: string; children: (ctx: LaneContext) => ComponentChildren }) {
  const ctx = useProject();
  const { loaded } = useStore();
  if (ctx.project && ctx.lane) return <>{children(ctx as LaneContext)}</>;
  const name = projectFromPath(getLocation().path);
  return (
    <Page title={title}>
      {!loaded ? (
        <Skeleton rows={6} />
      ) : ctx.project ? (
        <Empty title={`${name} has no lanes`}>Create a lane, or deploy with the CLI, to use this page.</Empty>
      ) : (
        <Empty title={`There is no project named ${name}`} action={<LinkButton to="/projects">All projects</LinkButton>}>
          It may have been deleted, or your account cannot see it.
        </Empty>
      )}
    </Page>
  );
}
