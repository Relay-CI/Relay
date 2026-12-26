import assert from "node:assert/strict";
import { test } from "node:test";
import { changesOf, hostsWithPairs, uniqueHosts } from "../src/lib/config.ts";
import { DEFAULT_LOOK, parseLook, serializeLook } from "../src/lib/look.ts";
import { pageFor } from "../src/lib/routes.ts";
import { mergeProjects, withoutSecrets } from "../src/lib/snapshot.ts";
import type { AppConfig, Project } from "../src/lib/api.ts";

const project = (env: object, services: object[] = []) => [{ name: "shop", envs: [{ app: "shop", env: "prod", branch: "main", ...env }], services }] as unknown as Project[];

test("a look survives saving and loading", () => {
  const look = { ...DEFAULT_LOOK, theme: "forest", font: "geist", density: "compact", css: "body { color: red }" };
  const saved = serializeLook(look);
  assert.deepEqual(parseLook(saved.theme_name, saved.theme_css), look);
  assert.deepEqual(serializeLook(DEFAULT_LOOK), { theme_name: "default", theme_css: "" });
});

test("looks saved by the previous dashboard still load", () => {
  const look = parseLook("unknown", "aside { background: var(--relay-bg) !important; border-right: none !important; }\n.mine { top: 0 }");
  assert.equal(look.theme, "default");
  assert.equal(look.sidebar, "flat");
  assert.equal(look.css, ".mine { top: 0 }");
});

test("hosts are cleaned and paired with www", () => {
  assert.deepEqual(hostsWithPairs("https://Example.com/path, app.example.com"), ["example.com", "www.example.com", "app.example.com"]);
  assert.deepEqual(hostsWithPairs("www.example.com"), ["www.example.com", "example.com"]);
  assert.deepEqual(uniqueHosts([" A.com", "a.com", ""]), ["a.com"]);
});

test("a save holds only what changed", () => {
  const saved = { mode: "udp", service_port: 3000, public_hosts: ["a.com"], git_token_set: true } as AppConfig;
  assert.deepEqual(changesOf(saved, { mode: "udp", service_port: 3000, public_hosts: ["a.com"] }), {});
  assert.deepEqual(changesOf(saved, { service_port: 0, project_root: "" }), { service_port: 0 });
  assert.deepEqual(changesOf(saved, { public_hosts: [] }), { public_hosts: [] });
  assert.deepEqual(changesOf(saved, { git_token: "" }), { git_token: "" });
  assert.deepEqual(changesOf({} as AppConfig, { git_token: "", volumes: [] }), {});
});

test("live events keep the details they do not carry", () => {
  const full = mergeProjects([], project({ replicas: 3, cpu_limit: "2" }, [{ name: "db", env: "prod", branch: "main", running: true }]), true);
  assert.equal(full[0].envs[0].running, undefined);
  const live = mergeProjects(full, project({ running: false }, [{ name: "db", env: "prod", branch: "main", running: false }]), false);
  assert.equal(live[0].envs[0].replicas, 3);
  assert.equal(live[0].envs[0].running, false);
  assert.equal(live[0].services[0].running, true);
  // A complete answer clears a limit that is gone, and keeps the live state.
  const next = mergeProjects(live, project({ replicas: 1 }), true);
  assert.equal(next[0].envs[0].cpu_limit, undefined);
  assert.equal(next[0].envs[0].running, false);
});

test("the copy kept in the tab holds no credentials", () => {
  const text = JSON.stringify(withoutSecrets(project({ webhook_secret: "s1", notification_webhooks: "https://hook", ip_allowlist: "10.0.0.1" })));
  assert.doesNotMatch(text, /s1|hook|10\.0/);
});

test("addresses open the right page", () => {
  const cases = { "/projects": "projects", "/p/shop": "overview", "/p/shop/deployments": "deployments", "/p/shop/deployments/abc": "deployment", "/p/shop/settings/build": "settings", "/p/shop/logs/builds": "logs", "/server": "operations", "/server/hosts": "server", "/server/users": "users", "/appearance": "appearance", "/p/shop/secrets/x": "missing", "/server/nope": "missing" };
  for (const [path, page] of Object.entries(cases)) assert.equal(pageFor(path), page, path);
});
