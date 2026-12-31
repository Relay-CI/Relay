const fs = require("fs");
const os = require("os");
const path = require("path");
const { execFileSync } = require("child_process");

// "ExecStart={ path=/opt/relay/bin/relayd ; argv[]=/opt/relay/bin/relayd ; ... }"
function execStartPath(output) {
  const match = /^ExecStart=\{ path=(\/[^;]*?) ;/m.exec(String(output || ""));
  return match ? match[1] : "";
}

// The relayd that the systemd service runs on this machine, or null.
function relaydService(run = execFileSync, platform = process.platform) {
  if (platform !== "linux") return null;
  try {
    const out = String(run("systemctl", ["show", "relayd.service", "--property=ExecStart", "--property=ActiveState"], { stdio: ["ignore", "pipe", "ignore"], timeout: 5000 }));
    const bin = execStartPath(out);
    return path.posix.basename(bin) === "relayd" ? { bin, active: /^ActiveState=active$/m.test(out) } : null;
  } catch {
    return null;
  }
}

// Updating any other copy than the one the service runs has no effect, so that
// one is the default.
function agentInstallDir(dir, env = process.env, service = relaydService()) {
  if (dir || env.RELAY_BIN_DIR) return path.resolve(dir || env.RELAY_BIN_DIR);
  if (service) return path.posix.dirname(service.bin);
  return path.join(os.homedir(), ".relay", "bin");
}

function writable(dir) {
  try {
    fs.mkdirSync(dir, { recursive: true });
    fs.accessSync(dir, fs.constants.W_OK);
    return true;
  } catch {
    return false;
  }
}

module.exports = { agentInstallDir, execStartPath, relaydService, writable };
