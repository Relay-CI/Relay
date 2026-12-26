const test = require("node:test");
const assert = require("node:assert/strict");
const crypto = require("crypto");
const fs = require("fs");
const http = require("http");
const os = require("os");
const path = require("path");
const { run, download } = require("./db-backup");

const lane = { app: "demo", env: "prod", branch: "main" };

function fakeAgent(results) {
  const calls = [];
  const lines = [];
  return {
    calls,
    lines,
    deps: {
      lane, transport: {}, headers: {}, pollMs: 0, log: (l) => lines.push(l),
      apiJSON: async (_t, method, p, body) => {
        calls.push([method, p.split("?")[0], body]);
        return results[method === "GET" ? "list" : "action"].shift();
      },
    },
  };
}

test("backup waits for the result and reports a failure", async () => {
  const good = fakeAgent({ action: [{ id: "a" }], list: [[{ id: "a", status: "running" }], [{ id: "a", status: "succeeded", size_bytes: 2048 }]] });
  await run("backup", { ...good.deps, args: { _: ["db", "backup"] } });
  assert.deepEqual(good.calls[0], ["POST", "/api/apps/backups", { ...lane, name: "db" }]);
  assert.match(good.lines.at(-1), /2\.0 KB/);
  const bad = fakeAgent({ action: [{ id: "a" }], list: [[{ id: "a", status: "failed", error: "disk full" }]] });
  await assert.rejects(run("backup", { ...bad.deps, args: { _: ["db", "backup"] } }), /disk full/);
});

test("restore needs a confirmation", async () => {
  const agent = fakeAgent({ action: [], list: [[{ id: "a", service: "db" }]] });
  const tty = process.stdin.isTTY;
  process.stdin.isTTY = true;
  try {
    await run("restore", { ...agent.deps, args: { _: ["db", "restore", "a"] }, prompt: async () => "no" });
  } finally {
    process.stdin.isTTY = tty;
  }
  assert.ok(!agent.calls.some(([m]) => m === "POST"));
});

test("download verifies the checksum and never overwrites", async (t) => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "relay-backup-test-"));
  const content = crypto.randomBytes(300_000);
  let sha = crypto.createHash("sha256").update(content).digest("hex");
  const server = http.createServer((req, res) => {
    if (req.url.endsWith("missing")) {
      res.writeHead(404);
      return res.end('{"error":"backup not found"}');
    }
    res.writeHead(200, { "X-Relay-SHA256": sha });
    res.end(content);
  });
  await new Promise((r) => server.listen(0, "127.0.0.1", r));
  t.after(() => {
    server.close();
    fs.rmSync(dir, { recursive: true, force: true });
  });
  const transport = { kind: "http", baseUrl: `http://127.0.0.1:${server.address().port}` };
  const target = path.join(dir, "a.dump");
  assert.equal(await download(transport, {}, "a", target), content.length);
  assert.deepEqual(fs.readFileSync(target), content);
  await assert.rejects(download(transport, {}, "a", target), /already exists/);
  await assert.rejects(download(transport, {}, "missing", path.join(dir, "b")), /backup not found/);
  sha = "0".repeat(64);
  await assert.rejects(download(transport, {}, "a", path.join(dir, "c")), /checksum/);
  assert.deepEqual(fs.readdirSync(dir), ["a.dump"]);
});
