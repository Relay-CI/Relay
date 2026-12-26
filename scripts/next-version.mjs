#!/usr/bin/env node
// Works out what the release workflow publishes. Reads all git tags on stdin.
//
//   git tag | node scripts/next-version.mjs beta
//   git tag | node scripts/next-version.mjs stable [v1.2.3-beta.4]
//
// Prints tag, source (the ref to build; empty means the pushed commit) and
// previous (the release to compare with) as GitHub Actions outputs.
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";

const parse = (tag) => {
  const m = /^v(\d+)\.(\d+)\.(\d+)(?:-beta\.(\d+))?$/.exec(tag.trim());
  return m && { tag: tag.trim(), core: [m[1], m[2], m[3]].map(Number), beta: m[4] === undefined ? Infinity : Number(m[4]) };
};
const compareCore = (a, b) => a.core[0] - b.core[0] || a.core[1] - b.core[1] || a.core[2] - b.core[2];
// A stable release counts as beta Infinity: newer than every beta of its version.
const compare = (a, b) => compareCore(a, b) || (a.beta === b.beta ? 0 : a.beta - b.beta);

export function plan(channel, tags, wanted = "") {
  const all = tags.map(parse).filter(Boolean).sort(compare);
  const stable = all.filter((v) => v.beta === Infinity).pop() || { tag: "", core: [0, 0, 0] };
  const betas = all.filter((v) => v.beta !== Infinity && compareCore(v, stable) > 0);
  const newest = betas.at(-1);
  if (channel === "beta") {
    const core = newest ? newest.core : [stable.core[0], stable.core[1], stable.core[2] + 1];
    return { tag: `v${core.join(".")}-beta.${newest ? newest.beta + 1 : 1}`, source: "", previous: all.at(-1)?.tag || "" };
  }
  if (channel !== "stable") throw new Error(`unknown channel ${channel}`);
  const beta = wanted ? betas.find((v) => v.tag === wanted) : newest;
  if (!beta) throw new Error(wanted ? `${wanted} is not a beta newer than ${stable.tag || "the first release"}` : "there is no beta to promote");
  return { tag: beta.tag.split("-")[0], source: beta.tag, previous: stable.tag };
}

if (process.argv[1] === fileURLToPath(import.meta.url)) {
  try {
    const result = plan(process.argv[2], readFileSync(0, "utf8").split("\n"), (process.argv[3] || "").trim());
    for (const [key, value] of Object.entries(result)) console.log(`${key}=${value}`);
  } catch (e) {
    console.error(e.message);
    process.exit(1);
  }
}
