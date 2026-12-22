const test = require("node:test");
const assert = require("node:assert/strict");
const { options } = require("./bench");
const args = {_:["bench"]};
test("bench uses prepared Station startup and bounded soak cycles", () => {
  assert.equal(options(args).MODE,"fresh");
  assert.equal(options({...args,warm:"true"}).MODE,"swap");
  assert.equal(options({...args,soak:"72h"}).SOAK_SECONDS,"259200");
  assert.equal(options({...args,density:"100"}).MODE,"density");
});
test("bench rejects unsupported or unsafe configurations", () => {
  for (const flags of [{compare:"station,x"}, {iterations:"0"}, {density:"1001"}, {soak:"8d"}, {cold:"true"}, {resume:"true"}, {workload:"unknown"}]) {
    assert.throws(() => options({...args,...flags}));
  }
});
