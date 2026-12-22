const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const os = require("node:os");
const path = require("node:path");
const {planStack, deployStack} = require("./stack");

function fixture(t) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "relay-stack-"));
  t.after(() => fs.rmSync(dir, {recursive:true,force:true}));
  for (const name of ["web","api","worker"]) fs.mkdirSync(path.join(dir,name));
  fs.writeFileSync(path.join(dir,"api","relay.json"), JSON.stringify({services:[{type:"relaydb",name:"db"}]}));
  const file = path.join(dir,"relay.stack.json");
  return services => {
    fs.writeFileSync(file, JSON.stringify({project:"store",services}));
    return planStack(file);
  };
}

test("order dependencies once and halt before dependents on failure", async t => {
  const plan = fixture(t)({
    web:{root:"web", depends_on:["api"]},
    worker:{root:"worker", protocol:"worker", depends_on:["api"]},
    api:{root:"api",engine:"docker"},
  });
  assert.deepEqual(plan.map(s=>s.app),["store-api","store-web","store-worker"]);
  assert.equal(plan[0].companions[0].type,"relaydb");
  const visited = [];
  await assert.rejects(deployStack(plan, async s => { visited.push(s.app); return false; }), /store-api/);
  assert.deepEqual(visited,["store-api"]);
});

test("reject cycles, missing services, escaping paths and unsupported combinations", t => {
  const plan = fixture(t);
  assert.throws(()=>plan({web:{root:"web",depends_on:["api"]}}),/Unknown/);
  assert.throws(()=>plan({web:{root:"web",depends_on:["web"]}}),/cycle/);
  assert.throws(()=>plan({web:{root:".."}}),/inside/);
  assert.throws(()=>plan({api:{root:"api",engine:"station"}}),/Docker/);
  assert.throws(()=>plan({worker:{root:"worker",protocol:"worker",hostname:"app.example.com"}}),/hostnames/);
});

test("stack CLI waits for each rollout and keeps the stack transport", async t => {
  const api = require("node:http");
  const cli = require("node:util").promisify(require("node:child_process").execFile);
  const [first] = fixture(t)({
    web:{root:"web",depends_on:["api"],hostname:"shop.example.com"},
    api:{root:"api",engine:"docker"},
  });
  const dir = path.dirname(first.dir);
  fs.writeFileSync(path.join(dir, "web", ".relay.json"), JSON.stringify({engine:"docker"}));
  const socket = process.platform === "win32" ? "\\\\.\\pipe\\relay-stack-"+process.pid : path.join(dir,"test.sock");
  const starts = [], finishes = [], events = [];
  const server = api.createServer(async (req,res) => {
    let raw = "";
    for await (const chunk of req) raw += chunk;
    const body = raw && JSON.parse(raw);
    const route = req.url;
    if (route === "/api/projects") return res.end(JSON.stringify(["store-api","store-web"].map(name => ({
      name, envs:[{env:"preview",branch:"main",engine:"station",stopped:true}]
    }))));
    if (route === "/api/sync/start") {
      starts.push(body.app);
      events.push("start");
      return res.end(JSON.stringify({session_id:String(starts.length)}));
    }
    if (route.startsWith("/api/sync/finish/")) {
      finishes.push(body);
      return res.end(JSON.stringify({id:String(starts.length)}));
    }
    if (route.startsWith("/api/logs/stream/")) return res.end("event: deploy-status\ndata: success\n\n");
    if (route.startsWith("/api/deploys/")) {
      events.push("complete");
      return res.end('{"status":"success"}');
    }
    res.end("{}");
  });
  await new Promise((resolve,reject) => server.once("error",reject).listen(socket,resolve));
  t.after(()=>server.close());
  await cli(process.execPath,[path.join(__dirname,"relay.js"),"stack","deploy","--socket",socket,"--no-prompt"], {
    cwd:dir,timeout:12000,env:{...process.env,RELAY_STATE_PATH:path.join(dir,"state.json")}
  });
  assert.deepEqual(starts,["store-api","store-web"]);
  assert.deepEqual(events,["start","complete","start","complete"]);
  assert.equal(finishes[0].require_companions,true);
  assert.equal(finishes[0].engine,"docker");
  assert.equal(finishes[1].engine,undefined);
  assert.equal(finishes[1].public_host,"shop.example.com");
});
