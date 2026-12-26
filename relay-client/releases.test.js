const test = require("node:test");
const assert = require("node:assert/strict");
const { compareVersions, newestTag } = require("./releases");

test("versions sort by semver, with numeric beta counters", () => {
  const order = ["v0.1.148", "0.1.149-beta.2", "0.1.149-beta.10", "v0.1.149", "0.2.0-beta.1", "0.2.0"];
  for (let i = 1; i < order.length; i++) {
    assert.ok(compareVersions(order[i - 1], order[i]) < 0, `${order[i - 1]} < ${order[i]}`);
    assert.ok(compareVersions(order[i], order[i - 1]) > 0);
  }
  assert.equal(compareVersions("v1.2.3", "1.2.3"), 0);
  assert.equal(compareVersions("dev", "1.2.3"), 0);
});

test("the beta channel moves to stable once that is newer", () => {
  const r = (tag_name, draft = false) => ({ tag_name, draft });
  assert.equal(newestTag([r("v0.1.149-beta.9"), r("v0.1.149-beta.10"), r("v0.1.148")]), "v0.1.149-beta.10");
  assert.equal(newestTag([r("v0.1.149-beta.10"), r("v0.1.149"), r("v0.1.150", true)]), "v0.1.149");
  assert.equal(newestTag([]), "");
});
