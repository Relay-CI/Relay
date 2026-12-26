"use strict";

/** Version order and release channels. Stable releases have no suffix, betas end in -beta.N. */

function parseSemver(v) {
  const m = /^v?(\d+)\.(\d+)\.(\d+)(?:-([0-9A-Za-z.-]+))?(?:\+.*)?$/i.exec(String(v || "").trim());
  return m && { core: [Number(m[1]), Number(m[2]), Number(m[3])], pre: m[4] ? m[4].split(".") : [] };
}

/** Negative when a is older than b. 0 when either is not a version. */
function compareVersions(a, b) {
  const va = parseSemver(a);
  const vb = parseSemver(b);
  if (!va || !vb) return 0;
  for (let i = 0; i < 3; i++) if (va.core[i] !== vb.core[i]) return va.core[i] - vb.core[i];
  if (!va.pre.length || !vb.pre.length) return vb.pre.length - va.pre.length;
  for (let i = 0; i < Math.max(va.pre.length, vb.pre.length); i++) {
    const x = va.pre[i];
    const y = vb.pre[i];
    if (x === undefined) return -1;
    if (y === undefined) return 1;
    if (x === y) continue;
    const nx = /^\d+$/.test(x);
    const ny = /^\d+$/.test(y);
    if (nx && ny) return Number(x) - Number(y);
    if (nx !== ny) return nx ? -1 : 1;
    return x < y ? -1 : 1;
  }
  return 0;
}

/** The newest tag for testers: a beta, or the stable release once that is newer. */
function newestTag(releases) {
  return (Array.isArray(releases) ? releases : [])
    .filter((r) => r && !r.draft && parseSemver(r.tag_name))
    .map((r) => String(r.tag_name))
    .sort(compareVersions)
    .pop() || "";
}

module.exports = { compareVersions, newestTag };
