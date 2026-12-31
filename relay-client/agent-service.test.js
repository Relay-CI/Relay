const test = require("node:test");
const assert = require("node:assert/strict");
const os = require("node:os");
const path = require("node:path");
const { agentInstallDir, execStartPath, relaydService } = require("./agent-service");

const shown = "ExecStart={ path=/opt/relay/bin/relayd ; argv[]=/opt/relay/bin/relayd --port 9090 ; ignore_errors=no ; pid=1 }\nActiveState=active\n";

test("finds the binary the service runs", () => {
  assert.equal(execStartPath(shown), "/opt/relay/bin/relayd");
  assert.equal(execStartPath("ExecStart=\nActiveState=inactive\n"), "");
  assert.deepEqual(relaydService(() => shown, "linux"), { bin: "/opt/relay/bin/relayd", active: true });
  assert.equal(relaydService(() => { throw new Error("no systemd"); }, "linux"), null);
  assert.equal(relaydService(() => shown.replaceAll("/relayd", "/env"), "linux"), null);
  assert.equal(relaydService(() => assert.fail("must not run"), "win32"), null);
});

test("installs over the service, unless told otherwise", () => {
  const service = { bin: "/opt/relay/bin/relayd", active: true };
  assert.equal(agentInstallDir("", {}, service), "/opt/relay/bin");
  assert.equal(agentInstallDir("chosen", {}, service), path.resolve("chosen"));
  assert.equal(agentInstallDir("", { RELAY_BIN_DIR: "env" }, service), path.resolve("env"));
  assert.equal(agentInstallDir("", {}, null), path.join(os.homedir(), ".relay", "bin"));
});
