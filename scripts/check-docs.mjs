#!/usr/bin/env node
// Fails when user-facing docs stop mentioning something the code supports.
// Each list below is read from the source, so adding a buildpack, CLI flag,
// direct mode or relay.config.json field without documenting it breaks CI.
//
//   node scripts/check-docs.mjs
import { readFileSync, readdirSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const root = join(dirname(fileURLToPath(import.meta.url)), "..");
const read = (p) => readFileSync(join(root, p), "utf8");
const goFiles = readdirSync(join(root, "relayd"))
  .filter((f) => f.endsWith(".go") && !f.endsWith("_test.go"))
  .map((f) => read(join("relayd", f)))
  .join("\n");

function section(text, start, end) {
  const i = text.indexOf(start);
  if (i < 0) throw new Error(`marker not found: ${start}`);
  const j = end ? text.indexOf(end, i + start.length) : -1;
  return text.slice(i, j < 0 ? undefined : j);
}

// Buildpack names, in detection order.
function buildpacks() {
  const names = new Map();
  for (const m of goFiles.matchAll(/func \(\w*\s*\*(\w+)\) Name\(\) string\s*\{\s*return "([^"]+)"\s*\}/g))
    names.set(m[1], m[2]);
  const list = section(goFiles, "func defaultBuildpacks() []Buildpack {", "\n}\n");
  return [...list.matchAll(/&(\w+)\{\}/g)].map((m) => {
    if (!names.has(m[1])) throw new Error(`no Name() for ${m[1]}`);
    return names.get(m[1]);
  });
}

// Every --flag in the CLI help text.
function cliFlags() {
  const help = section(read("relay-client/relay.js"), "relay${c.reset} - Relay deploy CLI", "\n`);");
  return [...new Set([...help.matchAll(/--([a-z][a-z0-9-]*)/g)].map((m) => m[1]))];
}

function directModes() {
  const body = section(read("relayd/direct_service.go"), "func directMode(", "\n}\n");
  return [...body.matchAll(/"([a-z+]+)"/g)].map((m) => m[1]);
}

function relayConfigFields() {
  const body = section(read("relayd/buildpack_config.go"), "type RelayConfig struct {", "\n}\n");
  return [...body.matchAll(/json:"([a-z_]+)/g)].map((m) => m[1]);
}

const checks = [
  { what: "buildpack", items: buildpacks(), docs: ["README.md", "site/src/app/docs/plugins/page.tsx"] },
  { what: "CLI flag", items: cliFlags(), docs: ["relay-client/README.md"], format: (f) => "--" + f },
  { what: "direct mode", items: directModes(), docs: ["docs/direct-services.md", "site/src/app/docs/direct-services/page.tsx"] },
  { what: "relay.config.json field", items: relayConfigFields(), docs: ["docs/configuration.md"] },
];

let failures = 0;
for (const { what, items, docs, format = (x) => x } of checks) {
  if (!items.length) {
    console.error(`could not read any ${what}s from the source; update this script`);
    failures++;
    continue;
  }
  for (const doc of docs) {
    const text = read(doc);
    const missing = items.filter((item) => {
      const word = format(item).replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
      return !new RegExp(`(^|[^a-z0-9_-])${word}($|[^a-z0-9_-])`).test(text);
    });
    for (const item of missing) console.error(`${doc}: missing ${what} ${format(item)}`);
    failures += missing.length;
  }
}
if (failures) {
  console.error(`\n${failures} documentation gap(s). Document them, or remove what the code no longer supports.`);
  process.exit(1);
}
console.log(`docs mention every ${checks.map((c) => c.what).join(", ")}`);
