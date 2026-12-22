const test = require("node:test");
const assert = require("node:assert/strict");
const http = require("node:http");
const fs = require("node:fs");
const path = require("node:path");
const os = require("node:os");
const execFile = require("node:util").promisify(require("node:child_process").execFile);

test("plain deploy keeps the stopped lane's dashboard engine", async t => {
  const cwd = fs.mkdtempSync(path.join(os.tmpdir(), "relay-engine-"));
  t.after(() => fs.rmSync(cwd, { recursive: true, force: true }));
  fs.writeFileSync(path.join(cwd, ".relay.json"), JSON.stringify({ engine: "docker" }));
  let payload;
  let cancelled;
  const server = http.createServer(async (req, res) => {
    let body = "";
    for await (const chunk of req) body += chunk;
    const replies = {
      "/api/projects": [{ name: "demo", envs: [
        { env: "prod", branch: "main", engine: "station", stopped: true }
      ] }],
      "/api/sync/start": { session_id: "test" },
      "/api/sync/plan/test": { need: [], delete: [] },
      "/api/sync/finish/test": { id: "deploy" }
    };
    if (req.url === "/api/sync/finish/test") payload = JSON.parse(body);
    if (req.url === "/api/deploys/cancel/deploy") cancelled = req.method;
    res.setHeader("Content-Type", "application/json");
    res.end(JSON.stringify(replies[req.url] || {}));
  });
  const socket = process.platform === "win32"
    ? "\\\\.\\pipe\\" + path.basename(cwd) : path.join(cwd, "agent.sock");
  await new Promise(resolve => server.listen(socket, resolve));
  t.after(() => server.close());
  async function deploy(branch, ...flags) {
    payload = undefined;
    await execFile(process.execPath, [path.join(__dirname, "relay.js"), "deploy",
      "--socket", socket,
      "--app", "demo", "--env", "prod", "--branch", branch, "--no-stream", ...flags],
      { cwd, env: { ...process.env, HOME: cwd, USERPROFILE: cwd, CI: "true" } });
    return payload.engine;
  }
  assert.equal(await deploy("main"), undefined);
  assert.equal(await deploy("main", "--force"), undefined);
  assert.equal(await deploy("main", "--engine", "docker"), "docker");
  assert.equal(await deploy("new"), "docker");
  fs.writeFileSync(path.join(cwd, ".relay.json"), "{}");
  fs.writeFileSync(path.join(cwd, "relay.config.json"), JSON.stringify({ engine: "docker" }));
  assert.equal(await deploy("main"), undefined);
  await execFile(process.execPath, [path.join(__dirname, "relay.js"), "cancel", "deploy", "--socket", socket], { cwd });
  assert.equal(cancelled, "POST");
});
