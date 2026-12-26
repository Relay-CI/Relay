"use strict";

const fs = require("fs");
const http = require("http");
const path = require("path");
const crypto = require("crypto");
const { Readable } = require("stream");
const { pipeline } = require("stream/promises");

const COMMANDS = new Set(["backup", "backups", "download", "restore", "delete-backup"]);

function formatSize(bytes) {
  const units = ["B", "KB", "MB", "GB", "TB"];
  let n = Number(bytes) || 0;
  let i = 0;
  while (n >= 1024 && i < units.length - 1) {
    n /= 1024;
    i++;
  }
  return `${i ? n.toFixed(1) : n} ${units[i]}`;
}

function openDownload(transport, apiPath, headers) {
  if (transport.kind === "socket") {
    return new Promise((resolve, reject) => {
      http
        .get({ socketPath: transport.socketPath, path: apiPath, headers }, (res) =>
          resolve({ status: res.statusCode, sha256: res.headers["x-relay-sha256"], body: res }))
        .on("error", reject);
    });
  }
  return fetch(transport.baseUrl.replace(/\/$/, "") + apiPath, { redirect: "error", headers }).then((res) => ({
    status: res.status,
    sha256: res.headers.get("x-relay-sha256"),
    body: Readable.fromWeb(res.body),
  }));
}

/** Save an archive. The target appears only once it is complete and verified. */
async function download(transport, headers, id, target) {
  if (fs.existsSync(target)) throw new Error(`${target} already exists; choose another name with --out`);
  const res = await openDownload(transport, `/api/apps/backups/download?id=${encodeURIComponent(id)}`, headers);
  if (res.status !== 200) {
    let text = "";
    for await (const chunk of res.body) text += chunk;
    let message = text;
    try {
      message = JSON.parse(text).error || text;
    } catch {}
    throw new Error(message || `HTTP ${res.status}`);
  }
  const partial = `${target}.partial`;
  const hash = crypto.createHash("sha256");
  try {
    await pipeline(res.body, async function* (source) {
      for await (const chunk of source) {
        hash.update(chunk);
        yield chunk;
      }
    }, fs.createWriteStream(partial, { mode: 0o600 }));
    if (res.sha256 && hash.digest("hex") !== res.sha256) throw new Error("the download is damaged: its checksum does not match");
    fs.renameSync(partial, target);
  } finally {
    fs.rmSync(partial, { force: true });
  }
  return fs.statSync(target).size;
}

async function run(sub, { args, transport, headers, lane, apiJSON, prompt, log = console.log, pollMs = 1000 }) {
  const query = new URLSearchParams(lane).toString();
  const list = () => apiJSON(transport, "GET", `/api/apps/backups?${query}`);
  const waitFor = async (id, field) => {
    for (;;) {
      const item = (await list()).find((b) => b.id === id);
      if (!item) throw new Error("the backup no longer exists");
      if (item[field] !== "running") return item;
      await new Promise((r) => setTimeout(r, pollMs));
    }
  };

  if (sub === "backup") {
    const name = String(args.name || args._[2] || "db").trim();
    const started = await apiJSON(transport, "POST", "/api/apps/backups", { ...lane, name });
    log(`Backing up ${name}...`);
    const done = await waitFor(started.id, "status");
    if (done.status !== "succeeded") throw new Error(`Backup failed: ${done.error}`);
    log(`Backup complete  id=${done.id}  ${formatSize(done.size_bytes)}`);
    return;
  }

  if (sub === "backups") {
    const items = await list();
    if (!items.length) log("No backups for this lane.");
    for (const b of items) {
      log(`  ${b.id}  ${new Date(b.created_at).toISOString().slice(0, 19).replace("T", " ")} UTC  ${b.service}  ${b.kind}  ${b.status}  ${formatSize(b.size_bytes)}`);
      if (b.error) log(`    ${b.error}`);
      if (b.restore_status) log(`    restore ${b.restore_status}${b.restore_error ? `: ${b.restore_error}` : ""}`);
    }
    return;
  }

  const id = String(args._[2] || "").trim();
  if (!id) throw new Error(`Usage: relay db ${sub} <backup-id>. List them with: relay db backups`);

  if (sub === "download") {
    const target = path.resolve(args.out || `${id}.dump`);
    log(`Saved ${target}  ${formatSize(await download(transport, headers, id, target))}`);
    return;
  }

  const item = (await list()).find((b) => b.id === id);
  if (!item) throw new Error(`No backup ${id} in ${lane.app}/${lane.env}/${lane.branch}`);
  const word = sub === "restore" ? "RESTORE" : "DELETE";
  if (String(args.yes) !== "true") {
    if (!process.stdin.isTTY) throw new Error(`Add --yes to ${sub} without a prompt`);
    if (sub === "restore") log(`This replaces all data in ${item.service} with the backup. The current data is saved as a new backup first.`);
    if (String(await prompt(`Type ${word} to confirm`, "")).trim() !== word) {
      log("Cancelled");
      return;
    }
  }
  if (sub === "delete-backup") {
    await apiJSON(transport, "DELETE", `/api/apps/backups?id=${encodeURIComponent(id)}`);
    log(`Deleted backup ${id}`);
    return;
  }
  await apiJSON(transport, "POST", "/api/apps/backups/restore", { id, confirm: "RESTORE" });
  log(`Restoring ${item.service}...`);
  const done = await waitFor(id, "restore_status");
  if (done.restore_status !== "succeeded") throw new Error(`Restore failed: ${done.restore_error}`);
  log(`Restored ${item.service} from ${id}`);
}

module.exports = { COMMANDS, run, download };
