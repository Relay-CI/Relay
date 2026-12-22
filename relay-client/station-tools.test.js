"use strict";
const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const { migrate, run } = require("./station-tools");

function fixture(t, body) {
  const home = fs.mkdtempSync(path.join(require("node:os").tmpdir(),"relay-station-test-"));
  t.after(() => fs.rmSync(home,{recursive:true,force:true}));
  const root = path.join(home,"project");
  fs.mkdirSync(root);
  const file = path.join(root,".relay.json");
  fs.writeFileSync(file,body);
  return {root,home,file};
}
test("dry-run, migration and exact rollback preserve credentials and Docker", t => {
  const input = '{ "engine": "docker", "token":"private-test-value" }\r\n';
  const {root,home,file}=fixture(t,input);
  const report = migrate(root,"dry-run",home);
  assert.deepEqual(report.blockers,[]);
  assert.equal(fs.readdirSync(home).length,1);
  assert.equal(fs.readFileSync(file,"utf8"),input);
  const result = migrate(root,"migrate",home);
  assert.equal(result.deployed,false);
  assert.equal(fs.readFileSync(file,"utf8"),input.replace("docker","station"));
  assert.doesNotMatch(JSON.stringify(report)+fs.readFileSync(result.record,"utf8"),/private-test-value/);
  migrate(root,"rollback-migration",home);
  assert.equal(fs.readFileSync(file,"utf8"),input);
  migrate(root,"migrate",home);
  fs.appendFileSync(file," ");
  assert.throws(()=>migrate(root,"rollback-migration",home),/matching migration/);
});
test("stateful projects and ambiguous sources fail closed", t => {
  const input = '{"engine":"docker","volumes":["postgres:/data"]}';
  const {root,home,file}=fixture(t,input);
  assert.ok(migrate(root,"dry-run",home).blockers.length);
  assert.throws(()=>migrate(root,"migrate",home),/Stateful/);
  assert.equal(fs.readFileSync(file,"utf8"),input);
  fs.writeFileSync(file,'{"engine":"docker","engine":"docker"}');
  assert.throws(()=>migrate(root,"migrate",home),/Ambiguous/);
  fs.writeFileSync(path.join(root,"relay.config.json"),'{"engine":"docker"}');
  assert.throws(()=>migrate(root,"migrate",home),/exactly one/);
});
test("migrate never applies implicitly or with ambiguous flags",async()=>{
  for(const flags of [{},{"dry-run":"false"},{"dry-run":"true","config-only":"true"},{"config-only":"true","dryrun":"true"}])
    await assert.rejects(run({_:["station","migrate"],...flags}),/config-only/);
});
