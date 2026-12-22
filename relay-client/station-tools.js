"use strict";
const fs = require("node:fs");
const path = require("node:path");
const os = require("node:os");
const http = require("node:http");
const { createHash, randomUUID } = require("node:crypto");
const { findRelayConfig } = require("./config");

const help = `relay station doctor | status | verify | stats | inspect [--app NAME]
  Reads local Linux Station via STATION_SOCKET or /run/station/station.sock.
  verify checks daemon connectivity, features and stats, not application readiness.
relay station migrate --dry-run [--dir DIR]
relay station migrate --config-only [--dir DIR]
relay station rollback-migration [--dir DIR]
  Only changes an explicit local Docker engine preference. No traffic changes,
  deployment, data copies, secret exports or Docker cleanup. Test a separate lane
  and verify domain, certificate, route, health, storage and backup settings first.`;

function get(socketPath, endpoint) {
  return new Promise((resolve, reject) => {
    const request = http.get({ socketPath, path: endpoint, agent: false }, res => {
      res.on("error", reject);
      if (res.statusCode !== 200) {
        res.resume();
        return reject(Error("Station " + endpoint + " returned HTTP " + res.statusCode));
      }
      const chunks = [];
      let size = 0;
      res.on("data", chunk => {
        if ((size += chunk.length) > 16 * 1024 * 1024) res.destroy(Error("Oversized Station response"));
        else chunks.push(chunk);
      });
      res.on("end", () => {
        try { resolve(JSON.parse(Buffer.concat(chunks).toString())); }
        catch { reject(Error("Invalid Station JSON")); }
      });
    });
    const timer = setTimeout(() => request.destroy(Error("Station request timed out")), 5000);
    request.on("close", () => clearTimeout(timer));
    request.on("error", reject);
  });
}

async function diagnose(action, app, socket = process.env.STATION_SOCKET || "/run/station/station.sock") {
  if (process.platform !== "linux") throw Error("Run diagnostics inside Linux or the Station WSL distribution.");
  const st = fs.lstatSync(socket);
  if (!st.isSocket() || (st.mode & 7)) throw Error("Expected a private Station Unix socket");
  const health = await get(socket, "/health");
  if (health?.ok !== true) throw Error("Station health check failed");
  const features = Array.isArray(health.features) ? health.features : [];
  const missing = ["publish","stats","wait-ready","logs","limits"].filter(f => !features.includes(f));
  const report = { socket, mode: (st.mode & 511).toString(8), features, missing };
  if (action === "doctor") return report;
  if (action === "verify" && missing.length) throw Error("Missing Station features: " + missing.join(", "));
  const { daemon, containers } = await get(socket, "/stats");
  if (!daemon?.pid || !daemon.version || (containers !== null && !Array.isArray(containers)))
    throw Error("Invalid Station statistics");
  const matches = (containers || []).filter(c => !app || app === c.app);
  if (app && !matches.length) throw Error("No matching Station workload");
  const result = { ...report, daemon, running: matches.filter(c => c.running).length };
  if (["stats", "inspect"].includes(action)) result.containers = matches.map(
    ({ id, app, pid, running, started, restarts, exit_code, limits, cgroup, ip, port }) =>
      ({ id, app, pid, running, started, restarts, exit_code, limits, cgroup,
         ...(action === "inspect" ? { ip, port } : {}) }));
  return result;
}

const hash = text => createHash("sha256").update(text).digest("hex");
function read(file) {
  const st = fs.lstatSync(file);
  if (!st.isFile() || st.nlink !== 1 || st.size > 1024 * 1024 || fs.realpathSync(file) !== file)
    throw Error("Expected a regular local configuration file without links");
  const bytes = fs.readFileSync(file);
  const text = bytes.toString("utf8");
  if (!bytes.equals(Buffer.from(text))) throw Error("Expected UTF-8 configuration");
  try {
    const config = JSON.parse(text);
    if (config && typeof config === "object" && !Array.isArray(config)) return { config, text, st };
  } catch { /* Avoid leaking input through JSON parse errors. */ }
  throw Error("Invalid configuration object");
}

function writeExclusive(file, data, mode) {
  const fd = fs.openSync(file, "wx", mode);
  try {
    try { fs.writeFileSync(fd, data); fs.fsyncSync(fd); }
    finally { fs.closeSync(fd); }
  } catch (error) {
    fs.unlinkSync(file);
    throw error;
  }
}

function syncDirectory(dir) {
  if (process.platform === "win32") return;
  const fd = fs.openSync(dir, "r");
  try { fs.fsyncSync(fd); } finally { fs.closeSync(fd); }
}

function migrate(dir, action, home = os.homedir()) {
  if (!["migrate", "dry-run", "rollback-migration"].includes(action)) throw Error(help);
  const root = fs.realpathSync(dir);
  const inherited = findRelayConfig(root);
  const files = [...new Set([inherited, ...[".relay/config.json",".relay.json","relay.config.json"]
    .map(f => path.join(root, f))].filter(f => f && fs.existsSync(f)))];
  const blockers = [];
  const rollback = action === "rollback-migration";
  const sources = files.map(file => ({ file, ...read(file) }));
  const explicit = sources.filter(s => Object.hasOwn(s.config, "engine"));
  if (explicit.length !== 1) blockers.push("Require exactly one explicit engine setting");
  if (files.some(f => ![".relay/config.json",".relay.json","relay.config.json"].some(n => path.join(root,n) === f)))
    blockers.push("Inherited repository configuration");
  if (["relay.stack.json","docker-compose.yml","docker-compose.yaml","compose.yml","compose.yaml"].some(f => fs.existsSync(path.join(root,f))))
    blockers.push("Multi-service project requires separate validation");
  const allowed = new Set(["app","branch","env","url","socket","token","engine","readiness_path","cpu_limit","mem_limit","project_root","dockerfile","install_cmd","build_cmd","start_cmd","build_context","protocol","replicas"]);
  for (const { config } of sources) {
    if (Object.keys(config).some(k => !allowed.has(k))) blockers.push("Stateful or unrecognized settings require review");
    if (config.protocol && !["port","traefik"].includes(config.protocol)) blockers.push("Only HTTP lanes supported");
    if ((config.replicas ?? 1) !== 1) blockers.push("Multiple replicas require review");
  }
  const src = explicit[0];
  const from = rollback ? "station" : "docker", to = rollback ? "docker" : "station";
  if (src?.config.engine !== from) blockers.push("Expected explicit " + from + " engine");
  const pattern = /("engine"\s*:\s*)"(docker|station)"/g;
  if (src && [...src.text.matchAll(pattern)].length !== 1) blockers.push("Ambiguous engine field");
  if (src && process.getuid && src.st.uid !== process.getuid()) blockers.push("Run as the configuration owner");
  if (src && !(src.st.mode & 0o200)) blockers.push("Read-only configuration");
  const result = { scope:"local engine preference only", from, to, blockers,
    unchecked:["server lane and deployment history","images and dependencies","secrets and environment","databases, volumes and backups","network, domains and TLS","limits and readiness"] };
  if (action === "dry-run") return result;
  if (blockers.length) throw Error(blockers.join(". "));
  // Preserve all bytes outside the engine token.
  // Only store a reversible change record, never the source or its secrets.
  const updated = src.text.replace(pattern, '$1"' + to + '"');
  if (JSON.parse(updated).engine !== to) throw Error("Cannot safely replace engine");
  const journal = path.join(home, ".relay-station-migrations");
  if (!rollback) fs.mkdirSync(journal, { recursive:true, mode:0o700 });
  if (fs.realpathSync(journal) !== journal) throw Error("Linked migration directory");
  const record = path.join(journal, hash(src.file + "\0" + (rollback ? updated : src.text)) + ".json");
  const expected = JSON.stringify({ before:hash(rollback ? updated : src.text), after:hash(rollback ? src.text : updated), original:"docker" });
  if (!rollback && !fs.existsSync(record)) {
    writeExclusive(record, expected, 0o600);
    syncDirectory(journal);
  } else if (!fs.existsSync(record) || read(record).text !== expected) {
    throw Error("Missing matching migration record or configuration changed");
  }
  const parent = path.dirname(src.file);
  const tmp = path.join(parent, ".relay-engine-" + randomUUID());
  writeExclusive(tmp, updated, 0o600);
  try {
    if (process.platform !== "win32") {
      if (fs.statSync(tmp).gid !== src.st.gid) fs.chownSync(tmp, src.st.uid, src.st.gid);
      fs.chmodSync(tmp, src.st.mode & 0o777);
    }
    const current = read(src.file);
    if (current.text !== src.text || current.st.ino !== src.st.ino) throw Error("Configuration changed");
    fs.renameSync(tmp, src.file);
    syncDirectory(parent);
  } finally { if (fs.existsSync(tmp)) fs.unlinkSync(tmp); }
  return { ...result, record, deployed:false };
}

async function run(args) {
  const action = args._[1];
  if (!action || args.help || action === "help") return console.log(help);
  if (args._.length !== 2) throw Error(help);
  const change = ["migrate","rollback-migration"].includes(action);
  const allowed = change ? ["_", "dir", ...(action === "migrate" ? ["dry-run","config-only"] : [])] : ["_","app"];
  if (Object.keys(args).some(k => !allowed.includes(k))) throw Error(help);
  if (change) {
    let op = action;
    if (action === "migrate") {
      if (args["dry-run"] === "true" && !args["config-only"]) op = "dry-run";
      else if (args["config-only"] !== "true" || args["dry-run"]) throw Error(help);
    }
    const result = migrate(args.dir || process.cwd(), op);
    console.log(JSON.stringify(result, null, 2));
    if (result.blockers.length) process.exitCode = 1;
  } else {
    if (!["doctor","status","inspect","stats","verify"].includes(action)) throw Error(help);
    console.log(JSON.stringify(await diagnose(action, args.app), null, 2));
  }
}
module.exports = { run, migrate, diagnose };
