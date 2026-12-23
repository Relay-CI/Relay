const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("fs");
const os = require("os");
const path = require("path");

const { setServerSession } = require("./config");
const { resolveTransport } = require("./deploy");

function tempDir(t) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "relay-deploy-test-"));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  return dir;
}

test("--dir selects that project's server even when cwd has another config", (t) => {
  const root = tempDir(t);
  const projectA = path.join(root, "a");
  const projectB = path.join(root, "b");
  fs.mkdirSync(projectA);
  fs.mkdirSync(projectB);
  fs.writeFileSync(path.join(projectA, ".relay.json"), JSON.stringify({ url: "https://server-a.example", token: "token-a" }));
  fs.writeFileSync(path.join(projectB, ".relay.json"), JSON.stringify({ url: "https://server-b.example", token: "token-b" }));

  const previousCwd = process.cwd();
  process.chdir(projectA);
  let transport;
  try {
    transport = resolveTransport({ dir: projectB });
  } finally {
    process.chdir(previousCwd);
  }
  assert.equal(transport.baseUrl, "https://server-b.example");
  assert.equal(transport.token, "token-b");
});

test("project URL resolves the login token saved for that server", (t) => {
  const root = tempDir(t);
  const project = path.join(root, "project");
  fs.mkdirSync(project);
  fs.writeFileSync(path.join(project, ".relay.json"), JSON.stringify({ url: "https://server-b.example" }));

  const previousStatePath = process.env.RELAY_STATE_PATH;
  const previousURL = process.env.RELAY_URL;
  const previousToken = process.env.RELAY_TOKEN;
  process.env.RELAY_STATE_PATH = path.join(root, "state.json");
  process.env.RELAY_URL = "https://old-server.example";
  process.env.RELAY_TOKEN = "old-global-token";
  t.after(() => {
    for (const [key, value] of [["RELAY_STATE_PATH", previousStatePath], ["RELAY_URL", previousURL], ["RELAY_TOKEN", previousToken]]) {
      if (value === undefined) delete process.env[key];
      else process.env[key] = value;
    }
  });
  setServerSession("https://server-b.example", { token: "token-b" });

  const transport = resolveTransport({ dir: project });
  assert.equal(transport.baseUrl, "https://server-b.example");
  assert.equal(transport.token, "token-b");
});

const { serverUrl, deploymentHost } = require("./deploy");

test("server URLs default to HTTPS and allow explicit HTTP", () => {
  assert.equal(serverUrl("Admin.Example.com:9090/relay/"), "https://admin.example.com:9090/relay");
  assert.equal(resolveTransport({url:"http://example.com:8080/relay/", token:"x"}).baseUrl, "http://example.com:8080/relay");
  assert.throws(() => serverUrl("ftp://example.com"), /HTTP/);
  assert.throws(() => serverUrl("http://user:pass@example.com"), /credentials/);
  assert.throws(() => serverUrl("https://user:pass@example.com"), /credentials/);
});

test("hostname prompt is optional and preserves automatic routing", async () => {
  assert.deepEqual(await deploymentHost({}, true, async () => ""), {});
  assert.deepEqual(await deploymentHost({}, false, assert.fail), {});
  assert.deepEqual(await deploymentHost({"no-prompt":true}, true, assert.fail), {});
  const route = {public_host:"app.example.com", mode:"traefik"};
  assert.deepEqual(await deploymentHost({}, true, async () => "https://APP.example.com/"), route);
  for (const flag of ["hostname","public-host"])
    assert.deepEqual(await deploymentHost({[flag]:"app.example.com"}, false, assert.fail), route);
  for (const hostname of ["http://x.com","a..com","foo.com:80","x.com/path","true"])
    await assert.rejects(deploymentHost({hostname}, false), /hostname/);
});

test("browser login ignores unrelated requests and binds the active config", {timeout:10000}, async t => {
  const dir = tempDir(t);
  const state = path.join(dir,"state.json");
  const cfg = path.join(dir,".relay","config.json");
  fs.mkdirSync(path.dirname(cfg));
  fs.writeFileSync(cfg, JSON.stringify({app:"demo", token:"old"}));
  const mock = path.join(dir,"mock.cjs");
  fs.writeFileSync(mock, [
    'global.fetch = async (url, opts) => {',
    'if (url !== "https://admin.example.com/api/auth/cli/exchange" || JSON.parse(opts.body).code !== "abc") throw Error("wrong exchange");',
    'return Response.json({token:"fresh", username:"admin", role:"owner"}); };'
  ].join("\n"));
  const child = require("child_process").spawn(process.execPath,
    ["-r",mock,path.join(__dirname,"relay.js"),"login","admin.example.com","--no-browser"],
    {cwd:dir,env:{...process.env,RELAY_STATE_PATH:state,RELAY_URL:""}});
  t.after(() => child.kill());
  const done = require("events").once(child,"exit");
  let output = "";
  for await (const chunk of child.stdout) {
    output += chunk;
    const match = output.match(/cli=1&port=(\d+)/);
    if (!match) continue;
    const local = "http://127.0.0.1:" + match[1];
    assert.equal((await fetch(local+"/favicon.ico")).status,404);
    assert.equal((await fetch(local+"/callback?code=abc")).status,200);
    break;
  }
  assert.equal((await done)[0],0);
  assert.deepEqual(JSON.parse(fs.readFileSync(cfg)),{app:"demo",url:"https://admin.example.com"});
  assert.equal(JSON.parse(fs.readFileSync(state)).server_sessions["https://admin.example.com"].token,"fresh");
});

test("direct service flags and configuration", () => {
  const {serviceOptions} = require("./deploy");
  assert.deepEqual(serviceOptions({protocol:"tcp", "host-port":"9100"}, {service_port:9000}),
    {mode:"tcp",host:9100,service:9000,direct:true,explicit:true});
  assert.equal(serviceOptions({}, {protocol:"turn"}).direct,true);
  assert.equal(serviceOptions({}, null, {mode:"udp"}).direct,true);
  assert.equal(serviceOptions({mode:"traefik"}).direct,false);
  for (const args of [{protocol:"bogus"},{protocol:"worker","host-port":"9000"},
    {protocol:"udp","service-port":"70000"},{protocol:"tcp",hostname:"x.test"},
    {protocol:"tcp+udp",replicas:"2"},{protocol:"turn",variant:"test"}])
    assert.throws(() => serviceOptions(args));
});

test("mode switches are detected before upload", () => {
  const {serviceOptions, modeSwitchReason} = require("./deploy");
  const tcp = serviceOptions({protocol:"tcp","service-port":"9000"});
  const http = serviceOptions({mode:"port"});
  assert.equal(modeSwitchReason(tcp, undefined), "");
  assert.match(modeSwitchReason(tcp, {mode:"traefik", active_slot:"blue"}), /running as traefik/);
  assert.match(modeSwitchReason(http, {mode:"udp", active_slot:"green"}), /running as udp/);
  assert.equal(modeSwitchReason(tcp, {mode:"traefik", active_slot:"blue", stopped:true}), "");
  assert.match(modeSwitchReason(tcp, {mode:"port", stopped:true, public_host:"a.example.com"}), /hostnames/);
  assert.equal(modeSwitchReason(tcp, {mode:"tcp", active_slot:"blue"}), "");
  assert.throws(() => serviceOptions({protocol:"tcp","service-port":"9000"}, {readiness_path:"/health"}), /switch-mode/);
  assert.equal(serviceOptions({protocol:"tcp","service-port":"9000","switch-mode":true}, {readiness_path:"/health"}).direct, true);
});
test("existing lanes keep even an automatic route without prompting", async () => {
  for (const lane of [{}, {public_host:"old.example.com"}]) {
    assert.deepEqual(await deploymentHost({}, true, assert.fail, lane), {});
    assert.equal((await deploymentHost({hostname:"new.example.com"}, true, assert.fail, lane)).public_host, "new.example.com");
  }
});

test("seeded lanes prompt once unless a hostname is already set", async () => {
  const seed = {has_deployed:false};
  const route = await deploymentHost({}, true, async () => "seed.example.com", seed);
  assert.equal(route.public_host, "seed.example.com");
  assert.deepEqual(await deploymentHost({}, true, assert.fail, {...seed, ...route}), {});
  assert.deepEqual(await deploymentHost({}, true, assert.fail, {has_deployed:true}), {});
});
