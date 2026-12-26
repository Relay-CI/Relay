import { useState } from "preact/hooks";
import { Plus } from "lucide-preact";
import { ago, laneName, plural } from "../lib/format.ts";
import { Link } from "../lib/router.tsx";
import { lanesOf, projectPath, useRole, useStore } from "../lib/store.ts";
import { CreateLane, laneState, laneURL } from "../shell/lane.tsx";
import { Button, Code, Empty, Page, Skeleton, Status } from "../ui/kit.tsx";

export default function Projects() {
  const { projects, deploys, loaded } = useStore();
  const { canCreate } = useRole();
  const [creating, setCreating] = useState(false);
  const create = canCreate && (
    <Button tone="primary" icon={<Plus size={15} />} onClick={() => setCreating(true)}>
      New project
    </Button>
  );
  return (
    <Page title="Projects" intro={loaded && projects.length ? `${plural(projects.length, "project")} on this server.` : undefined} actions={projects.length > 0 && create}>
      {!loaded ? (
        <Skeleton />
      ) : projects.length === 0 ? (
        <>
          <Empty title="Deploy your first app" action={create}>
            Run this in your app's folder. Relay detects the framework, builds it and puts it online.
          </Empty>
          <Code block>relay deploy --stream</Code>
        </>
      ) : (
        <div class="table-box">
          <table class="table stack-table">
            <thead>
              <tr>
                <th>Project</th>
                <th>Lanes</th>
                <th>Address</th>
                <th class="right">Last deployment</th>
              </tr>
            </thead>
            <tbody>
              {projects.map((project) => {
                const lanes = lanesOf(project, deploys);
                const last = deploys.find((d) => d.app === project.name);
                const url = lanes.map(laneURL).find(Boolean);
                return (
                  <tr key={project.name}>
                    <td>
                      <Link class="name" to={projectPath(project.name)}>
                        {project.name}
                      </Link>
                    </td>
                    <td>
                      <span class="row">
                        {lanes.slice(0, 5).map((lane) => {
                          const { tone, label } = laneState(lane);
                          return (
                            <Link key={laneName(lane)} class="quiet" to={projectPath(project.name, "", lane)} title={label}>
                              <Status tone={tone}>{laneName(lane)}</Status>
                            </Link>
                          );
                        })}
                        {lanes.length > 5 && <span class="quiet">+{lanes.length - 5}</span>}
                      </span>
                    </td>
                    <td>
                      {url && (
                        <a href={url} target="_blank" rel="noreferrer">
                          {url.replace(/^https?:\/\//, "")}
                        </a>
                      )}
                    </td>
                    <td class="right quiet">{ago(last?.created_at)}</td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      )}
      {creating && <CreateLane onClose={() => setCreating(false)} />}
    </Page>
  );
}
