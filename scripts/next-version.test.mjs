import test from "node:test";
import assert from "node:assert/strict";
import { plan } from "./next-version.mjs";

const pick = (...args) => { const { tag, source, previous } = plan(...args); return [tag, source, previous]; };

test("betas count up to the next patch release", () => {
  assert.deepEqual(pick("beta", []), ["v0.0.1-beta.1", "", ""]);
  assert.deepEqual(pick("beta", ["v0.1.99", "v0.1.148", "junk"]), ["v0.1.149-beta.1", "", "v0.1.148"]);
  assert.deepEqual(pick("beta", ["v0.1.148", "v0.1.149-beta.9", "v0.1.149-beta.10"]), ["v0.1.149-beta.11", "", "v0.1.149-beta.10"]);
  assert.deepEqual(pick("beta", ["v0.1.149-beta.10", "v0.1.149"]), ["v0.1.150-beta.1", "", "v0.1.149"]);
  assert.deepEqual(pick("beta", ["v0.1.149", "v0.2.0-beta.1"]), ["v0.2.0-beta.2", "", "v0.2.0-beta.1"]);
});

test("a stable release promotes a beta that is newer than the last stable", () => {
  const tags = ["v0.1.148", "v0.1.149-beta.1", "v0.1.149-beta.2"];
  assert.deepEqual(pick("stable", tags), ["v0.1.149", "v0.1.149-beta.2", "v0.1.148"]);
  assert.deepEqual(pick("stable", tags, "v0.1.149-beta.1"), ["v0.1.149", "v0.1.149-beta.1", "v0.1.148"]);
  assert.throws(() => plan("stable", tags, "v0.1.150-beta.1"), /not a beta/);
  assert.throws(() => plan("stable", tags, "main; rm -rf /"), /not a beta/);
  assert.throws(() => plan("stable", [...tags, "v0.1.149"]), /no beta/);
});
