import type { EnvInfo, Project } from "./api.ts";

// Present in /api/projects, absent from live events.
const DETAIL_FIELDS = ["cpu_limit", "mem_limit", "resource_mode", "buildpack_kind", "replicas", "running_replicas", "variants", "has_deployed"] as const;

const key = (env: EnvInfo) => `${env.env}\n${env.branch}`;

/**
 * Live events carry less detail than /api/projects, so keep the known values.
 * `complete` marks a full answer, where a missing field means "not set".
 */
export function mergeProjects(before: Project[], next: Project[], complete: boolean): Project[] {
  const known = new Map(before.map((p) => [p.name, p]));
  return next
    .map((project) => {
      const old = known.get(project.name);
      const lanes = new Map((old?.envs ?? []).map((env) => [key(env), env]));
      const envs = (project.envs ?? []).map((env) => {
        const previous = lanes.get(key(env));
        if (!previous) return env;
        if (complete) return { ...env, running: env.running ?? previous.running };
        const merged: Record<string, unknown> = { ...env };
        for (const field of DETAIL_FIELDS) merged[field] ??= previous[field];
        return merged as unknown as EnvInfo;
      });
      const services = (project.services ?? []).map((service) => {
        if (complete) return service;
        const previous = old?.services.find((s) => s.name === service.name && s.env === service.env && s.branch === service.branch);
        return previous ? { ...service, running: previous.running } : service;
      });
      return { ...project, envs, services };
    })
    .sort((a, b) => a.name.localeCompare(b.name));
}

/** The copy kept in the tab must not hold credentials. */
export function withoutSecrets(projects: Project[]): Project[] {
  return projects.map((project) => ({
    ...project,
    envs: project.envs.map(({ webhook_secret: _w, notification_webhooks: _n, ip_allowlist: _i, ...env }) => env),
  }));
}
