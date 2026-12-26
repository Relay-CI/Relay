const test = require("node:test");
const assert = require("node:assert/strict");
const http = require("http");
const path = require("path");
const { execFile } = require("child_process");

test("relay logs without an ID follows the app, or the chosen target", async (t) => {
  const streams = [];
  const server = http.createServer((req, res) => {
    const url = new URL(req.url, "http://x");
    if (url.searchParams.get("app") === "none") {
      res.writeHead(404);
      return res.end('{"error":"sql: no rows in result set"}');
    }
    if (url.pathname === "/api/runtime/logs/targets") {
      return res.end(JSON.stringify({ default_target: "app-1", targets: [{ id: "svc-db", service: "db", kind: "service" }, { id: "app-1", label: "App", kind: "app" }] }));
    }
    streams.push([url.pathname, url.searchParams.get("target"), url.searchParams.get("tail")]);
    res.end("data: hello from the app\n\n");
  });
  await new Promise((r) => server.listen(0, "127.0.0.1", r));
  t.after(() => server.close());
  const relay = (app, ...extra) => new Promise((resolve) => execFile(process.execPath, [
    path.join(__dirname, "relay.js"), "logs", "--url", `http://127.0.0.1:${server.address().port}`, "--token", "t",
    "--app", app, "--env", "prod", "--branch", "main", ...extra,
  ], (err, stdout, stderr) => resolve({ code: err ? err.code : 0, out: stdout + stderr })));

  const [app, db, wrong, none] = await Promise.all([relay("demo"), relay("demo", "--target", "db", "--tail", "5"), relay("demo", "--target", "nope"), relay("none")]);
  assert.match(app.out, /hello from the app/);
  assert.deepEqual(streams.sort(), [["/api/runtime/logs/stream", "app-1", "200"], ["/api/runtime/logs/stream", "svc-db", "5"]]);
  assert.equal(db.code, 0);
  assert.ok(wrong.code !== 0 && /Available: db, App/.test(wrong.out));
  assert.ok(none.code !== 0 && /No lane none\/prod\/main/.test(none.out));
});
