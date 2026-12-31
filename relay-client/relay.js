#!/usr/bin/env node
// On Windows, switch the console to UTF-8 (code page 65001) before any output
// so that arrows (→), checkmarks (✓), and other Unicode symbols render correctly
// instead of showing garbled multi-byte sequences like â†' or âœ".
if (process.platform === "win32") {
  try {
    require("child_process").execSync("chcp 65001", { stdio: "pipe" });
  } catch (_) {}
}
/**
 * relay CLI  â€”  Node 18+
 *
 * Transport modes
 * â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€
 * HTTPS (default)   --url https://127.0.0.1:8080  --token TOKEN
 * Unix socket      --socket /path/to/relay.sock   (no token needed â€” socket ACL is auth)
 *                  env: RELAY_SOCKET=/path/to/relay.sock
 *
 * Commands
 * â”€â”€â”€â”€â”€â”€â”€â”€
 *   init            write .relay.json with defaults
 *   deploy          sync workspace and trigger a build + rollout
 *   status          show the latest deploy status for an app/env/branch
 *   logs <id>       stream or print logs for a deploy ID
 *   list            list recent deploys (optionally filtered by --app)
 *   projects        list projects and their environments
 *   rollback        roll back to previous image or another lane's image
 *   start/stop/restart   control a running app container
 *   secrets list    list secret keys for an app/env/branch
 *   secrets add     add or update a secret
 *   secrets rm      remove a secret
 *   plugin list     list installed buildpack plugins
 *   plugin search   search the plugin catalog
 *   plugin install  install a buildpack plugin from a JSON file
 *   plugin install-url  install a buildpack plugin from a verified HTTPS URL
 *   plugin remove   remove a buildpack plugin by name
 */

("use strict");

const fs = require("fs");
const fsp = require("fs/promises");
const http = require("http");
const https = require("https");
const readline = require("readline");
const path = require("path");
const os = require("os");
const crypto = require("crypto");
const { execFileSync, execSync, spawnSync } = require("child_process");
const { putBundleBatched } = require("./sync-bundle");
const {
  serverUrl: parseServerUrl,
  deploymentHost,
  serviceOptions,
  modeSwitchReason,
  flagOn,
  directModes,
  resolveDeployArgs,
  resolveServerArgs,
  resolveTransport,
  normalizeLaneEnv,
} = require("./deploy");
const {
  findRepositoryRoot,
  loadRelayConfig,
  saveRelayConfig,
  loadRelayState,
  saveRelayState,
  normalizeServerUrl,
  getServerSession,
  setServerSession,
  deleteServerSession,
  getWorkspaceVersion,
  setWorkspaceVersion,
  getWorkspaceLocalFingerprint,
  setWorkspaceLocalFingerprint,
} = require("./config");

const CLI_VERSION = (() => {
  try {
    return String(require("./package.json").version || "dev");
  } catch {
    return "dev";
  }
})();

const RELEASES_API_LATEST =
  "https://api.github.com/repos/Relay-CI/Relay/releases/latest";

// â”€â”€â”€ ANSI colours (disabled when stdout is not a TTY) â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€

const tty = process.stdout.isTTY;
const c = {
  reset: tty ? "\x1b[0m" : "",
  bold: tty ? "\x1b[1m" : "",
  dim: tty ? "\x1b[2m" : "",
  green: tty ? "\x1b[32m" : "",
  yellow: tty ? "\x1b[33m" : "",
  red: tty ? "\x1b[31m" : "",
  cyan: tty ? "\x1b[36m" : "",
  white: tty ? "\x1b[97m" : "",
};

function ok(msg) {
  console.log(`${c.green}\u2713${c.reset} ${msg}`);
}
function warn(msg) {
  console.log(`${c.yellow}!${c.reset} ${msg}`);
}
function err(msg) {
  console.error(`${c.red}\u2717${c.reset} ${msg}`);
}
function info(msg) {
  console.log(`${c.dim}\u2192${c.reset} ${msg}`);
}

function die(msg) {
  err(msg);
  process.exit(1);
}

function laneDisplayName(env) {
  const normalized = normalizeLaneEnv(env);
  if (normalized === "dev") return "dev";
  if (normalized === "prod") return "production";
  return normalized || String(env || "").trim();
}

// â”€â”€â”€ Utilities â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€

function nowMs() {
  return Date.now();
}

const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));

function formatDuration(ms) {
  if (!Number.isFinite(ms) || ms < 0) return "0ms";
  if (ms < 1000) return `${ms}ms`;
  const totalSeconds = Math.round(ms / 100) / 10;
  if (totalSeconds < 60) return `${totalSeconds}s`;
  const minutes = Math.floor(totalSeconds / 60);
  const seconds = Math.round((totalSeconds % 60) * 10) / 10;
  return `${minutes}m ${seconds}s`;
}

function isTerminalDeployStatus(status) {
  const s = String(status || "").toLowerCase();
  return s === "success" || s === "failed";
}

async function waitForTerminalDeployStatus(
  transport,
  deployId,
  timeoutMs = 180000,
  pollMs = 2000,
) {
  const started = nowMs();
  let last = null;
  while (nowMs() - started < timeoutMs) {
    last = await apiJSON(transport, "GET", `/api/deploys/${deployId}`);
    if (isTerminalDeployStatus(last?.status)) return last;
    await sleep(pollMs);
  }
  return last;
}

function statusColor(status) {
  if (!status) return c.dim;
  const s = String(status).toLowerCase();
  if (s === "success") return c.green;
  if (s === "failed" || s === "error") return c.red;
  if (s === "running" || s === "queued") return c.yellow;
  return c.dim;
}

function createSpinner(label) {
  const frames = ["|", "/", "-", "\\"];
  const startedAt = nowMs();
  let frame = 0;
  let timer = null;
  let lastLineLen = 0;

  const render = (text) => {
    const line = `${frames[frame]} ${text}`;
    const pad = Math.max(0, lastLineLen - line.length);
    process.stdout.write(`\r${line}${" ".repeat(pad)}`);
    lastLineLen = line.length;
    frame = (frame + 1) % frames.length;
  };

  return {
    start(extra = "") {
      render(extra ? `${label} ${extra}` : label);
      timer = setInterval(
        () => render(extra ? `${label} ${extra}` : label),
        120,
      );
    },
    update(extra = "") {
      render(extra ? `${label} ${extra}` : label);
    },
    stop(success, detail = "") {
      if (timer) clearInterval(timer);
      const elapsed = formatDuration(nowMs() - startedAt);
      const sym = success
        ? `${c.green}\u2713${c.reset}`
        : `${c.red}\u2717${c.reset}`;
      const line = `${sym} ${label}${detail ? ` ${c.dim}${detail}${c.reset}` : ""} ${c.dim}(${elapsed})${c.reset}`;
      const pad = Math.max(
        0,
        lastLineLen - line.replace(/\x1b\[[0-9;]*m/g, "").length,
      );
      process.stdout.write(`\r${line}${" ".repeat(pad)}\n`);
      lastLineLen = 0;
    },
  };
}

function parseArgs(argv) {
  const out = { _: [] };
  for (let i = 0; i < argv.length; i++) {
    const a = argv[i];
    if (a.startsWith("--")) {
      const raw = a.slice(2);
      // Support both --key value and --key=value styles
      const eqIdx = raw.indexOf("=");
      if (eqIdx !== -1) {
        out[raw.slice(0, eqIdx)] = raw.slice(eqIdx + 1);
      } else {
        const v =
          argv[i + 1] && !argv[i + 1].startsWith("--") ? argv[++i] : "true";
        out[raw] = v;
      }
    } else {
      out._.push(a);
    }
  }
  return out;
}

const { compareVersions, newestTag } = require("./releases");
const { agentInstallDir, relaydService, writable } = require("./agent-service");

function isOlderVersion(installed, latest) {
  return compareVersions(installed, latest) < 0;
}

function httpsGet(url) {
  return new Promise((resolve, reject) => {
    const follow = (u, redirects) => {
      if (redirects > 10) {
        reject(new Error("Too many redirects"));
        return;
      }
      https
        .get(
          u,
          {
            headers: {
              "User-Agent": "relay-cli",
              Accept: "application/vnd.github+json",
            },
          },
          (res) => {
            if (
              (res.statusCode === 301 || res.statusCode === 302) &&
              res.headers.location
            ) {
              res.resume(); // drain so socket is released
              follow(res.headers.location, redirects + 1);
              return;
            }
            const chunks = [];
            res.on("data", (ch) => chunks.push(ch));
            res.on("end", () =>
              resolve({ status: res.statusCode, body: Buffer.concat(chunks) }),
            );
            res.on("error", reject);
          },
        )
        .on("error", reject);
    };
    follow(url, 0);
  });
}

function httpsDownload(url, dest) {
  return new Promise((resolve, reject) => {
    const follow = (u, redirects) => {
      if (redirects > 10) {
        reject(new Error("Too many redirects"));
        return;
      }
      https
        .get(u, { headers: { "User-Agent": "relay-cli" } }, (res) => {
          if (
            (res.statusCode === 301 || res.statusCode === 302) &&
            res.headers.location
          ) {
            res.resume(); // drain so socket is released
            follow(res.headers.location, redirects + 1);
            return;
          }
          if (res.statusCode !== 200) {
            res.resume(); // drain so socket is released
            reject(new Error(`HTTP ${res.statusCode}`));
            return;
          }
          const out = fs.createWriteStream(dest);
          res.pipe(out);
          out.on("finish", resolve);
          out.on("error", reject);
        })
        .on("error", reject);
    };
    follow(url, 0);
  });
}

async function fetchLatestReleaseTag({ beta = false } = {}) {
  if (beta) {
    const { status, body } = await httpsGet(RELEASES_API_LATEST.replace(/\/latest$/, "?per_page=50"));
    if (status !== 200) throw new Error(`GitHub API returned HTTP ${status}`);
    const tag = newestTag(JSON.parse(body.toString("utf8")));
    if (!tag) throw new Error("GitHub lists no releases");
    return tag;
  }
  const { status, body } = await httpsGet(RELEASES_API_LATEST);
  if (status !== 200) throw new Error(`GitHub API returned HTTP ${status}`);
  let json;
  try {
    json = JSON.parse(body.toString("utf8"));
  } catch {
    throw new Error("Could not parse latest release from GitHub");
  }
  const tag = String(json.tag_name || "").trim();
  if (!tag) throw new Error("Latest release has no tag_name");
  return tag;
}

function readBinaryVersion(binPath) {
  if (!fs.existsSync(binPath)) return "";
  const out = spawnSync(binPath, ["--version"], { encoding: "utf8" });
  if (out.error || out.status !== 0) return "";
  return String(out.stdout || "").trim();
}

async function readJSONIfExists(p) {
  try {
    return JSON.parse(await fsp.readFile(p, "utf8"));
  } catch {
    return null;
  }
}

function normalizeWorkspaceKey(rootDir) {
  return path.resolve(rootDir);
}

function workspaceManifestCacheKey(rootDir, ignoreKey) {
  return `${normalizeWorkspaceKey(rootDir)}|${ignoreKey || "default"}`;
}

function loadManifestCache(rootDir, ignoreKey) {
  const state = loadRelayState();
  const key = workspaceManifestCacheKey(rootDir, ignoreKey);
  return state.manifest_cache?.[key]?.files || {};
}

function saveManifestCache(rootDir, ignoreKey, files) {
  const state = loadRelayState();
  if (!state.manifest_cache) state.manifest_cache = {};
  const key = workspaceManifestCacheKey(rootDir, ignoreKey);
  state.manifest_cache[key] = {
    saved_at: Date.now(),
    files,
  };
  saveRelayState(state);
}

function formatDoctorStatus(status) {
  const normalized = String(status || "info").toLowerCase();
  if (normalized === "ok") return `${c.green}ok${c.reset}`;
  if (normalized === "warn") return `${c.yellow}warn${c.reset}`;
  if (normalized === "error") return `${c.red}error${c.reset}`;
  return `${c.dim}info${c.reset}`;
}

function printDoctorCheck(label, check) {
  const summary = check?.summary || "";
  console.log(`  ${label.padEnd(18)} ${formatDoctorStatus(check?.status)}  ${summary}`);
  if (check?.detail) {
    console.log(`  ${"".padEnd(18)} ${c.dim}${check.detail}${c.reset}`);
  }
  if (check?.hint) {
    console.log(`  ${"".padEnd(18)} ${c.dim}${check.hint}${c.reset}`);
  }
}

function isLocalTransport(transport) {
  if (!transport) return false;
  if (transport.kind === "socket") return true;
  try {
    const u = new URL(transport.baseUrl);
    const host = String(u.hostname || "").toLowerCase();
    return host === "127.0.0.1" || host === "localhost" || host === "::1";
  } catch {
    return false;
  }
}

function commandOutput(bin, args = []) {
  const out = spawnSync(bin, args, { encoding: "utf8" });
  if (out.error) return { ok: false, text: out.error.message };
  if (out.status !== 0) {
    return {
      ok: false,
      text: String(out.stderr || out.stdout || `exit ${out.status}`).trim(),
    };
  }
  return { ok: true, text: String(out.stdout || "").trim() };
}

// ─── Browser launch ─────────────────────────────────────────────────────────

// process.platform reports "linux" inside WSL2, not "win32" — detect WSL
// explicitly so login/etc. can hand off to the Windows host's browser
// instead of trying (and silently failing) a Linux xdg-open that usually
// isn't installed in a minimal WSL2 distro.
function isWSL() {
  if (process.env.WSL_DISTRO_NAME || process.env.WSL_INTEROP) return true;
  try {
    return /microsoft/i.test(fs.readFileSync("/proc/version", "utf8"));
  } catch (_) {
    return false;
  }
}

// Best-effort browser launch. Returns true if a launch was attempted and the
// child process spawned without an immediate error; false otherwise (caller
// should fall back to printing the URL for the user to click).
function openInBrowser(url) {
  const { spawn } = require("child_process");
  try {
    let child;
    if (process.platform === "win32" || isWSL()) {
      // Avoid cmd.exe interpreting the callback port separator as a command.
      child = spawn("rundll32.exe", ["url.dll,FileProtocolHandler", url], {
        detached: true,
        stdio: "ignore",
        windowsHide: true,
      });
    } else {
      const openCmd = process.platform === "darwin" ? "open" : "xdg-open";
      child = spawn(openCmd, [url], {
        detached: true,
        stdio: "ignore",
      });
    }
    child.on("error", (err) => {
      console.log(
        `  ${c.dim}(auto-open failed: ${err.message} — use the link above)${c.reset}`,
      );
    });
    child.unref();
    return true;
  } catch (err) {
    console.log(
      `  ${c.dim}(auto-open failed: ${err.message} — use the link above)${c.reset}`,
    );
    return false;
  }
}

// ─── Interactive setup wizard ─────────────────────────────────────────────────

function prompt(question, defaultVal = "") {
  return new Promise((resolve) => {
    const rl = readline.createInterface({
      input: process.stdin,
      output: process.stdout,
    });
    const hint = defaultVal ? ` ${c.dim}(${defaultVal})${c.reset}` : "";
    rl.question(`  ${question}${hint}: `, (answer) => {
      rl.close();
      resolve(answer.trim() || defaultVal);
    });
  });
}

const WIZARD_ENV_OPTIONS = ["dev", "staging", "production", "preview"];

async function promptSelect(question, options, defaultVal) {
  const normalized = options.map((opt) => String(opt));
  let fallback = String(defaultVal || normalized[0] || "");
  if (!normalized.includes(fallback)) fallback = normalized[0] || "";

  console.log(`  ${question}:`);
  normalized.forEach((opt, i) => {
    const mark = opt === fallback ? "*" : " ";
    console.log(`    ${mark} ${i + 1}) ${opt}`);
  });

  const defaultIndex = Math.max(1, normalized.indexOf(fallback) + 1);
  const raw = await prompt(`Choose 1-${normalized.length}`, String(defaultIndex));
  const input = String(raw || "").trim().toLowerCase();

  const asNum = Number.parseInt(input, 10);
  if (Number.isInteger(asNum) && asNum >= 1 && asNum <= normalized.length) {
    return normalized[asNum - 1];
  }

  const exact = normalized.find((opt) => opt.toLowerCase() === input);
  if (exact) return exact;

  const byPrefix = normalized.find((opt) => opt.toLowerCase().startsWith(input));
  if (byPrefix) return byPrefix;

  warn(`Unknown option "${raw}". Using ${fallback}.`);
  return fallback;
}

function promptSecret(question) {
  return new Promise((resolve) => {
    const rl = readline.createInterface({
      input: process.stdin,
      output: process.stdout,
    });
    // Mask input so the token is not echoed to the terminal.
    rl._writeToOutput = (str) => {
      if (str === "\n" || str === "\r\n" || str === "\r")
        process.stdout.write("\n");
    };
    rl.question(`  ${question}: `, (answer) => {
      rl.close();
      resolve(answer.trim());
    });
  });
}

function escapeHtml(value) {
  return String(value ?? "")
    .replace(/&/g, "&amp;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;")
    .replace(/"/g, "&quot;")
    .replace(/'/g, "&#39;");
}

function renderCLILoginCallbackPage(user, role) {
  const safeUser = escapeHtml(user || "Unknown user");
  const safeRole = escapeHtml(role || "member");
  return `<!doctype html>
<html lang="en">
  <head>
    <meta charset="utf-8" />
    <meta name="viewport" content="width=device-width, initial-scale=1" />
    <title>Relay CLI Login Complete</title>
    <style>
      :root {
        color-scheme: dark;
        --bg: #090b0e;
        --panel: rgba(17, 21, 27, 0.94);
        --line: rgba(207, 220, 234, 0.14);
        --text: #eef3f8;
        --muted: #95a3b3;
        --accent: #f28a41;
        --accent-soft: rgba(242, 138, 65, 0.16);
        --teal: #7ed8d3;
        --shadow: 0 30px 100px rgba(0, 0, 0, 0.45);
      }
      * { box-sizing: border-box; }
      body {
        margin: 0;
        min-height: 100vh;
        display: grid;
        place-items: center;
        padding: 24px;
        font-family: "Segoe UI", Inter, system-ui, sans-serif;
        color: var(--text);
        background:
          radial-gradient(circle at 18% 14%, rgba(242, 138, 65, 0.16), transparent 26%),
          radial-gradient(circle at 82% 12%, rgba(126, 216, 211, 0.14), transparent 22%),
          linear-gradient(180deg, #090b0e 0%, #06080a 100%);
      }
      .card {
        width: min(560px, 100%);
        border-radius: 28px;
        padding: 28px;
        background:
          linear-gradient(155deg, rgba(242, 138, 65, 0.12), rgba(126, 216, 211, 0.08) 55%, rgba(255, 255, 255, 0.02)),
          var(--panel);
        border: 1px solid var(--line);
        box-shadow: var(--shadow);
        backdrop-filter: blur(18px);
      }
      .eyebrow {
        margin: 0 0 10px;
        text-transform: uppercase;
        letter-spacing: 0.24em;
        font-size: 0.72rem;
        color: var(--muted);
      }
      h1 {
        margin: 0;
        font-size: clamp(1.8rem, 4vw, 2.4rem);
        line-height: 1.05;
        letter-spacing: -0.04em;
      }
      p {
        margin: 14px 0 0;
        color: var(--muted);
        line-height: 1.65;
      }
      .status {
        display: inline-flex;
        align-items: center;
        gap: 10px;
        margin-top: 18px;
        padding: 10px 14px;
        border-radius: 999px;
        border: 1px solid rgba(126, 216, 211, 0.2);
        background: rgba(126, 216, 211, 0.08);
        color: var(--teal);
        font-weight: 600;
      }
      .dot {
        width: 10px;
        height: 10px;
        border-radius: 999px;
        background: currentColor;
        box-shadow: 0 0 14px currentColor;
      }
      .identity {
        margin-top: 22px;
        padding: 16px 18px;
        border-radius: 18px;
        border: 1px solid var(--line);
        background: rgba(255, 255, 255, 0.03);
      }
      .identity-label {
        text-transform: uppercase;
        letter-spacing: 0.16em;
        font-size: 0.72rem;
        color: var(--accent);
      }
      .identity-name {
        margin-top: 10px;
        font-size: 1.15rem;
        font-weight: 700;
      }
      .identity-role {
        margin-top: 6px;
        color: var(--muted);
        text-transform: capitalize;
      }
      .actions {
        display: flex;
        flex-wrap: wrap;
        gap: 10px;
        margin-top: 24px;
      }
      .button {
        appearance: none;
        border: 0;
        border-radius: 14px;
        padding: 12px 16px;
        cursor: pointer;
        font: inherit;
      }
      .button--primary {
        background: linear-gradient(90deg, #c46a2d, #f28a41);
        color: #fff7f2;
        font-weight: 700;
      }
      .button--ghost {
        background: rgba(255, 255, 255, 0.04);
        color: var(--text);
        border: 1px solid var(--line);
      }
      .footer {
        margin-top: 18px;
        font-size: 0.88rem;
        color: var(--muted);
      }
      @media (max-width: 640px) {
        .card { padding: 22px; border-radius: 22px; }
        .actions { flex-direction: column; }
        .button { width: 100%; }
      }
    </style>
  </head>
  <body>
    <main class="card">
      <div class="eyebrow">Relay CLI</div>
      <h1>Login complete.</h1>
      <div class="status"><span class="dot"></span>Token handed off to your local Relay CLI session</div>
      <p>The browser authentication step is finished. Relay CLI should continue in your terminal now.</p>
      <section class="identity" aria-label="Signed in account">
        <div class="identity-label">Signed in as</div>
        <div class="identity-name">${safeUser}</div>
        <div class="identity-role">${safeRole}</div>
      </section>
      <div class="actions">
        <button class="button button--primary" type="button" onclick="window.close()">Close this tab</button>
        <button class="button button--ghost" type="button" onclick="location.href='about:blank'">Clear page</button>
      </div>
      <div class="footer">If the terminal does not continue, return to the CLI window and check for a timeout or connection error.</div>
    </main>
  </body>
</html>`;
}

// Show a config value that's already set — no prompt needed.
function showConfigField(label, value) {
  console.log(
    `  ${label}  ${c.dim}${value}${c.reset}  ${c.dim}(from existing config)${c.reset}`,
  );
}

async function runSetupWizard(args, cfgPath, missingFields = []) {
  // Determine which fields are genuinely missing (passed in from resolveOrSetup).
  const missing = new Set(missingFields);
  const needAll = missing.size === 0; // legacy: wizard called without context

  if (needAll) {
    console.log(
      `\n${c.bold}Relay setup${c.reset}  ${c.dim}Answer a few questions to get connected.${c.reset}\n`,
    );
  } else {
    console.log(
      `\n${c.bold}Relay setup${c.reset}  ${c.dim}Fill in the missing fields below.${c.reset}\n`,
    );
  }
  console.log(
    `  ${c.dim}.relay.json stores CLI connection defaults. relay.json is for companion services only.${c.reset}\n`,
  );

  const existingCfg = loadRelayConfig(path.dirname(cfgPath)).data || {};

  // ── 1. Connection type ──
  const needConn = needAll || missing.has("url") || missing.has("token") || missing.has("socket");
  let socket = args.socket || existingCfg.socket || process.env.RELAY_SOCKET || null;
  let url = args.url || existingCfg.url || process.env.RELAY_URL || null;
  const savedSession = url ? getServerSession(url) : null;
  let token = args.token || existingCfg.token || savedSession?.token || process.env.RELAY_TOKEN || null;

  let useSocket = Boolean(socket && !url);
  if (needConn) {
    const connRaw = await prompt(
      `Connection type  ${c.dim}[socket = local Unix socket,  http/https = remote / token]${c.reset}`,
      useSocket ? "socket" : "https",
    );
    useSocket = connRaw.toLowerCase().startsWith("s");

    if (useSocket) {
      socket = await prompt(
        "Socket path",
        socket || path.join(".", "data", "relay.sock"),
      );
      url = null;
    } else {
      if (needAll || missing.has("url") || !url) {
        url = await prompt("Server URL", url || "https://127.0.0.1:8080");
      } else {
        showConfigField("Server URL", url);
      }
      url = parseServerUrl(url);
      const configMatchesServer =
        !existingCfg.url ||
        normalizeServerUrl(existingCfg.url) === normalizeServerUrl(url);
      token =
        args.token ||
        (configMatchesServer ? existingCfg.token : null) ||
        getServerSession(url)?.token ||
        process.env.RELAY_TOKEN ||
        null;
      if (!token) {
        token = await promptSecret("Auth token (hidden)");
      } else {
        console.log(`  ${c.dim}Auth token: (using saved token)${c.reset}`);
      }
    }
  } else {
    // All connection fields already set — just echo them.
    if (socket) showConfigField("Socket   ", socket);
    else {
      showConfigField("Server URL", url || "https://127.0.0.1:8080");
      console.log(`  ${c.dim}Auth token: (using saved token)${c.reset}`);
    }
  }

  // ── 2. App details ──
  console.log("");
  const defaultApp = path
    .basename(process.cwd())
    .replace(/[^a-z0-9-]/gi, "-")
    .toLowerCase();

  let app, env, branch;

  const existingApp = args.app || process.env.RELAY_APP || existingCfg.app;
  if (needAll || missing.has("app") || !existingApp) {
    app = await prompt("App name", existingApp || defaultApp);
  } else {
    app = existingApp;
    showConfigField("App name ", app);
  }

  const existingEnv = normalizeLaneEnv(args.env || process.env.RELAY_ENV || existingCfg.env);
  if (needAll || missing.has("env") || !existingEnv) {
    env = normalizeLaneEnv(
      await promptSelect("Env lane", WIZARD_ENV_OPTIONS, laneDisplayName(existingEnv || "dev") || "dev"),
    );
  } else {
    env = existingEnv;
    showConfigField("Env      ", laneDisplayName(env) || env);
  }

  const existingBranch = args.branch || process.env.RELAY_BRANCH || existingCfg.branch;
  if (needAll || missing.has("branch") || !existingBranch) {
    branch = await prompt("Branch  ", existingBranch || "main");
  } else {
    branch = existingBranch;
    showConfigField("Branch   ", branch);
  }

  console.log(
    `  ${c.dim}Tip: deactivate a lane with: relay stop --app ${app} --env ${env} --branch ${branch}${c.reset}`,
  );

  // ── 3. Engine ──
  console.log("");
  const existingEngine = args.engine || process.env.RELAY_ENGINE || existingCfg.engine;
  let engine;
  if (needAll || missing.has("engine") || !existingEngine) {
    const engineRaw = await prompt(
      `Engine   ${c.dim}[docker = recommended,  station = experimental runtime]${c.reset}`,
      existingEngine || "docker",
    );
    engine = engineRaw.toLowerCase().startsWith("d") ? "docker" : "station";
  } else {
    engine = existingEngine;
    showConfigField("Engine   ", engine);
  }

  // ── 4. Confirm save ──
  console.log("");
  const saveRaw = await prompt(`Save to ${path.basename(cfgPath)}?`, "yes");
  if (saveRaw.toLowerCase().startsWith("y")) {
    const cfg = {};
    if (socket) cfg.socket = socket;
    if (url && !socket) cfg.url = parseServerUrl(url);
    if (token) cfg.token = token === getServerSession(cfg.url)?.token ? undefined : token;
    if (app) cfg.app = app;
    if (env) cfg.env = env;
    if (branch) cfg.branch = branch;
    cfg.engine = engine;
    saveRelayConfig(cfg, path.dirname(cfgPath));
    ok(`Saved ${cfgPath}`);
  }
  console.log("");

  return { socket, url, token, app, env, branch, engine };
}

/**
 * When the user is connected but has no .relay.json, offer a numbered list of
 * existing server projects to choose from.  Returns { app, env, branch, engine }
 * when a selection is made, or null to fall through to the standard wizard.
 */
async function pickExistingProject(transport) {
  try {
    const projects = await apiJSON(transport, "GET", "/api/projects");
    if (!Array.isArray(projects) || !projects.length) return null;

    // Build flat list of app/env/branch triples.
    const choices = [];
    for (const p of projects) {
      for (const e of p.envs || []) {
        choices.push({ app: p.name, env: e.env, branch: e.branch, engine: e.engine || "docker" });
      }
    }
    if (!choices.length) return null;

    console.log(`\n${c.bold}Projects on this server:${c.reset}\n`);
    choices.forEach((ch, i) => {
      const branchStr = ch.branch !== "main" ? ` ${c.dim}(${ch.branch})${c.reset}` : "";
      console.log(`  ${c.dim}${i + 1})${c.reset} ${c.bold}${ch.app}${c.reset} › ${ch.env}${branchStr}`);
    });
    console.log(`  ${c.dim}${choices.length + 1}) Create a new project${c.reset}\n`);

    const raw = await prompt(`Pick a number (1–${choices.length + 1})`, `${choices.length + 1}`);
    const num = parseInt(raw, 10);
    if (!Number.isInteger(num) || num < 1 || num > choices.length + 1) return null;
    if (num === choices.length + 1) return null; // user wants a new project
    return choices[num - 1];
  } catch {
    return null;
  }
}

/**
 * Resolve transport (and optionally deploy args) from cli/env/config.
 * When resolution fails and stdin is a TTY, launch the interactive setup
 * wizard rather than crashing with a raw error message.
 */
// Extract which fields are missing from a resolveDeployArgs/resolveTransport error message.
function parseMissingFields(msg) {
  const missing = [];
  if (!msg) return missing;
  if (msg.includes("token") || msg.includes("socket")) missing.push("token");
  if (msg.includes("app")) missing.push("app");
  if (msg.includes("env")) missing.push("env");
  if (msg.includes("branch")) missing.push("branch");
  return missing;
}

async function resolveOrSetup(args, { needDeploy = false } = {}) {
  const cfgPath = path.join(process.cwd(), ".relay.json");

  // Fast path — everything resolves from current flags/env/config.
  try {
    const transport = resolveTransport(args);
    const resolved = needDeploy ? resolveDeployArgs(args) : null;
    return { transport, resolved };
  } catch {}
  // If --dir is specified (e.g. relay deploy --dir ./site), also try loading
  // config from that directory before giving up and running the wizard.
  if (args.dir) {
    const dirCfg = loadRelayConfig(path.resolve(args.dir));
    if (dirCfg.path) {
      if (!args.url && !args.socket && dirCfg.data.url) args.url = dirCfg.data.url;
      if (!args.socket && dirCfg.data.socket) args.socket = dirCfg.data.socket;
      // resolveTransport scopes saved credentials to the selected server.
      if (!args.app && dirCfg.data.app) args.app = dirCfg.data.app;
      if (!args.env && dirCfg.data.env) args.env = dirCfg.data.env;
      if (!args.branch && dirCfg.data.branch) args.branch = dirCfg.data.branch;
      if (!args.engine && dirCfg.data.engine) args.engine = dirCfg.data.engine;
      try {
        const transport = resolveTransport(args);
        const resolved = needDeploy ? resolveDeployArgs(args) : null;
        return { transport, resolved };
      } catch {}
    }
  }

  // Collect the actual error(s) so we can tell the user what's missing.
  let resolveError = "";
  try { resolveTransport(args); } catch (e) { resolveError = e.message; }
  if (!resolveError && needDeploy) {
    try { resolveDeployArgs(args); } catch (e) { resolveError = e.message; }
  }

  if (!process.stdin.isTTY) {
    // Non-interactive (CI/scripts): surface the error directly.
    die(resolveError || "Configuration incomplete.");
  }

  // Surface reason before wizard so the user understands why it fired.
  if (resolveError) {
    console.log(`\n${c.yellow}!${c.reset} ${c.dim}${resolveError.replace(/\n/g, "  ")}${c.reset}`);
  }

  const repoRelayPath = path.join(process.cwd(), "relay.json");
  if (fs.existsSync(repoRelayPath) && !fs.existsSync(cfgPath)) {
    console.log(
      `\n${c.dim}Found relay.json in this folder. That file defines companion services; CLI auth/defaults belong in .relay.json.${c.reset}`,
    );
  }

  const missingFields = parseMissingFields(resolveError);

  // ── Project picker: when connection is already set but app/env/branch are
  //    missing and no .relay.json exists (fresh folder), offer the user a list
  //    of existing projects to pick from instead of filling them in manually.
  const onlyAppMissing = missingFields.every((f) => ["app", "env", "branch"].includes(f)) && missingFields.length > 0;
  if (onlyAppMissing && !fs.existsSync(cfgPath) && process.stdin.isTTY) {
    // If we can establish a transport with current connection args, try the picker.
    let existingTransport = null;
    try { existingTransport = resolveTransport(args); } catch {}
    if (existingTransport) {
      const picked = await pickExistingProject(existingTransport);
      if (picked) {
        args.app = picked.app;
        args.env = picked.env;
        args.branch = picked.branch;
        if (picked.engine) args.engine = picked.engine;
      }
    }
  }

  const wiz = await runSetupWizard(args, cfgPath, missingFields);
  // Patch args so the re-resolution picks up wizard answers as CLI overrides.
  if (wiz.socket) args.socket = wiz.socket;
  if (wiz.url) args.url = wiz.url;
  if (wiz.token) args.token = wiz.token;
  if (wiz.app) args.app = wiz.app;
  if (wiz.env) args.env = wiz.env;
  if (wiz.branch) args.branch = wiz.branch;
  if (wiz.engine) args.engine = wiz.engine;
  try {
    const transport = resolveTransport(args);
    const resolved = needDeploy ? resolveDeployArgs(args) : null;
    return { transport, resolved };
  } catch (e2) {
    die(e2.message);
  }
}

// â”€â”€â”€ Transport layer â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€
//
// A "transport" is one of:
//   { kind: "http",   baseUrl: "https://127.0.0.1:8080", token: "..." }
//   { kind: "socket", socketPath: "/run/relay.sock",    token: ""    }
//
// All request helpers below accept a transport and route accordingly.
// Unix-socket connections don't require a token because file-system permissions
// (mode 0600) already restrict access to the user running relayd.

function tokenHeader(token) {
  return token
    ? { "X-Relay-Token": token, Authorization: `Bearer ${token}` }
    : {};
}

function authFailureHint() {
  if (!process.env.RELAY_TOKEN) return "";
  let cfg = {};
  try {
    cfg = loadRelayConfig(process.cwd()).data || {};
  } catch {}
  if (cfg.token && cfg.token !== process.env.RELAY_TOKEN) {
    return " RELAY_TOKEN is set and overrides the token saved in .relay.json; unset RELAY_TOKEN or pass --token from relay login.";
  }
  return " Check that RELAY_TOKEN or .relay.json contains a current token. If this server uses user accounts, run relay login again.";
}

/**
 * Make a raw request over a Unix socket or plain HTTP and return
 * { status, text }.  Does NOT throw on 4xx/5xx â€” callers decide.
 */
function rawRequest(
  transport,
  method,
  apiPath,
  extraHeaders = {},
  body = undefined,
) {
  if (transport.kind === "socket") {
    return new Promise((resolve, reject) => {
      const headers = {
        "Content-Type": "application/json",
        ...tokenHeader(transport.token),
        ...extraHeaders,
      };
      if (body !== undefined) {
        const encoded = typeof body === "string" ? body : JSON.stringify(body);
        headers["Content-Length"] = Buffer.byteLength(encoded);
      }
      const req = http.request(
        { socketPath: transport.socketPath, method, path: apiPath, headers },
        (res) => {
          const chunks = [];
          res.on("data", (d) => chunks.push(d));
          res.on("end", () =>
            resolve({
              status: res.statusCode,
              text: Buffer.concat(chunks).toString("utf8"),
            }),
          );
        },
      );
      req.on("error", reject);
      if (body !== undefined) {
        req.write(typeof body === "string" ? body : JSON.stringify(body));
      }
      req.end();
    });
  }

  // HTTP transport â€” use global fetch (Node 18+)
  const url = `${transport.baseUrl.replace(/\/$/, "")}${apiPath}`;
  const fetchOpts = {
    redirect: "error",
    method,
    headers: {
      "Content-Type": "application/json",
      ...tokenHeader(transport.token),
      ...extraHeaders,
    },
  };
  if (body !== undefined)
    fetchOpts.body = typeof body === "string" ? body : JSON.stringify(body);
  return fetch(url, fetchOpts).then(async (res) => ({
    status: res.status,
    text: await res.text(),
  }));
}

async function apiJSON(transport, method, apiPath, body = undefined) {
  const { status, text } = await rawRequest(
    transport,
    method,
    apiPath,
    {},
    body,
  );
  let json;
  try {
    json = JSON.parse(text);
  } catch {
    json = { raw: text };
  }
  if (status >= 400) {
    const baseMessage =
      json && json.error ? json.error : `HTTP ${status}: ${text}`;
    const e = new Error(
      status === 401 || status === 403
        ? `${baseMessage}.${authFailureHint()}`
        : baseMessage,
    );
    e.status = status;
    e.json = json;
    throw e;
  }
  return json;
}

/** PUT a file (raw binary) over the transport. */
function putFile(transport, apiPath, absPath) {
  if (transport.kind === "socket") {
    return new Promise((resolve, reject) => {
      const stat = fs.statSync(absPath);
      const headers = {
        ...tokenHeader(transport.token),
        "Content-Length": stat.size,
      };
      const req = http.request(
        {
          socketPath: transport.socketPath,
          method: "PUT",
          path: apiPath,
          headers,
        },
        (res) => {
          res.resume();
          res.on("end", () => {
            if (res.statusCode >= 400) {
              const hint =
                res.statusCode === 401 || res.statusCode === 403
                  ? `.${authFailureHint()}`
                  : "";
              reject(new Error(`HTTP ${res.statusCode}${hint}`));
              return;
            }
            resolve();
          });
        },
      );
      req.on("error", reject);
      fs.createReadStream(absPath).pipe(req);
    });
  }

  // HTTP â€” streaming PUT via fetch
  const url = `${transport.baseUrl.replace(/\/$/, "")}${apiPath}`;
  return fetch(url, {
    redirect: "error",
    method: "PUT",
    headers: tokenHeader(transport.token),
    duplex: "half",
    body: fs.createReadStream(absPath),
  }).then(async (res) => {
    const txt = await res.text();
    if (!res.ok) {
      let j;
      try {
        j = JSON.parse(txt);
      } catch {}
      const baseMessage = j && j.error ? j.error : `HTTP ${res.status}: ${txt}`;
      throw new Error(
        res.status === 401 || res.status === 403
          ? `${baseMessage}.${authFailureHint()}`
          : baseMessage,
      );
    }
  });
}

/** Stream an arbitrary SSE endpoint and print `data:` lines to stdout. */
function streamSSELines(transport, apiPath) {
  function consume(stream) {
    return new Promise((resolve, reject) => {
      let buf = "";
      stream.on("data", (chunk) => {
        buf += chunk.toString("utf8");
        let idx;
        while ((idx = buf.indexOf("\n\n")) >= 0) {
          const frame = buf.slice(0, idx);
          buf = buf.slice(idx + 2);
          for (const line of frame.split("\n")) {
            if (line.startsWith("data:")) {
              const text = line.slice(5).trimStart();
              if (text && text !== "[DONE]") process.stdout.write(text + "\n");
            }
          }
        }
      });
      stream.on("end", resolve);
      stream.on("error", reject);
    });
  }
  if (transport.kind === "socket") {
    const http = require("http");
    return new Promise((resolve, reject) => {
      const req = http.request(
        {
          socketPath: transport.socketPath,
          method: "GET",
          path: apiPath,
          headers: tokenHeader(transport.token),
        },
        (res) => {
          if (res.statusCode >= 400) {
            const chunks = [];
            res.on("data", (d) => chunks.push(d));
            res.on("end", () =>
              reject(new Error(`HTTP ${res.statusCode}: ${Buffer.concat(chunks)}`)),
            );
            return;
          }
          consume(res).then(resolve, reject);
        },
      );
      req.on("error", reject);
      req.end();
    });
  }
  const url = `${transport.baseUrl.replace(/\/$/, "")}${apiPath}`;
  return fetch(url, { redirect: "error", method: "GET", headers: tokenHeader(transport.token) }).then((res) => {
    if (!res.ok) return res.text().then((t) => { throw new Error(`HTTP ${res.status}: ${t}`); });
    const { Readable } = require("stream");
    return consume(Readable.fromWeb(res.body));
  });
}

/** Read an SSE stream via the transport. Returns final deploy status string. */
function streamLogsTransport(transport, deployId) {
  const apiPath = `/api/logs/stream/${deployId}`;

  function consumeSSE(incomingMsg) {
    return new Promise((resolve) => {
      let buf = "";
      let lastWasStatus = false;
      let lastLineLen = 0;
      let deployStatus = null;
      let resolved = false;
      let idleTimer = null;

      function finish() {
        if (resolved) return;
        resolved = true;
        if (idleTimer) clearTimeout(idleTimer);
        if (lastWasStatus) process.stdout.write("\n");
        resolve(deployStatus);
      }

      function resetIdleTimer() {
        if (idleTimer) clearTimeout(idleTimer);
        // Some deploys emit no lines after the build completes; don't block forever.
        idleTimer = setTimeout(() => {
          try {
            if (typeof incomingMsg.destroy === "function")
              incomingMsg.destroy();
          } catch {}
          finish();
        }, 45000);
      }

      resetIdleTimer();

      function processFrame(frame) {
        let eventName = "message";
        const dataLines = [];
        for (const line of frame.split("\n")) {
          if (line.startsWith("event: ")) {
            eventName = line.slice(7).trim();
            continue;
          }
          if (line.startsWith("data: ")) {
            dataLines.push(line.slice(6));
          }
        }
        if (!dataLines.length) return;
        let content = dataLines.join("\n");
        if (eventName === "deploy-status") {
          try {
            const j = JSON.parse(content);
            if (j?.status) deployStatus = j.status;
          } catch {
            deployStatus = content.trim();
          }
          return;
        }
        try {
          const j = JSON.parse(content);
          if (typeof j?.message === "string") content = j.message;
        } catch {}
        const text = content.replace(/\r/g, "");
        const isProgress =
          /(^progress|building|downloading|uploading|extracting|running|compiling|transpiling|installing|bundling)/i.test(
            text,
          ) ||
          text.includes("%") ||
          (text.length < 120 &&
            (text.endsWith("...") ||
              text.endsWith(".") ||
              text.endsWith("/") ||
              text.includes(" => ")));
        if (isProgress) {
          const pad = Math.max(0, lastLineLen - text.length);
          process.stdout.write(`\r${text}${" ".repeat(pad)}`);
          lastLineLen = text.length;
          lastWasStatus = true;
        } else {
          if (lastWasStatus) {
            process.stdout.write("\n");
            lastWasStatus = false;
            lastLineLen = 0;
          }
          console.log(text);
        }
      }

      incomingMsg.on("data", (chunk) => {
        if (resolved) return;
        resetIdleTimer();
        buf += chunk.toString("utf8");
        let idx;
        while ((idx = buf.indexOf("\n\n")) >= 0) {
          processFrame(buf.slice(0, idx));
          buf = buf.slice(idx + 2);
        }
      });
      incomingMsg.on("end", () => {
        finish();
      });
      incomingMsg.on("error", () => {
        finish();
      });
    });
  }

  if (transport.kind === "socket") {
    return new Promise((resolve, reject) => {
      const req = http.request(
        {
          socketPath: transport.socketPath,
          method: "GET",
          path: apiPath,
          headers: tokenHeader(transport.token),
        },
        (res) => {
          if (res.statusCode >= 400) {
            const chunks = [];
            res.on("data", (d) => chunks.push(d));
            res.on("end", () =>
              reject(
                new Error(
                  `log stream HTTP ${res.statusCode}: ${Buffer.concat(chunks)}`,
                ),
              ),
            );
            return;
          }
          consumeSSE(res).then(resolve, reject);
        },
      );
      req.on("error", reject);
      req.end();
    });
  }

  // HTTP transport
  const url = `${transport.baseUrl.replace(/\/$/, "")}${apiPath}`;
  return fetch(url, {
    redirect: "error",
    method: "GET",
    headers: tokenHeader(transport.token),
  }).then((res) => {
    if (!res.ok)
      return res.text().then((t) => {
        throw new Error(`log stream HTTP ${res.status}: ${t}`);
      });
    // Convert web ReadableStream â†’ Node stream for uniform processing
    const { Readable } = require("stream");
    const nodeStream = Readable.fromWeb(res.body);
    return consumeSSE(nodeStream);
  });
}

// â”€â”€â”€ File scanning helpers â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€

function defaultIgnore(rel) {
  const top = rel.split("/")[0];
  const base = path.posix.basename(rel);
  const ignoreTop = new Set([
    "node_modules",
    ".git",
    ".next",
    "dist",
    ".turbo",
    "coverage",
    ".relay",
    "cache",
    "bin",
    "obj",
    "target",
  ]);
  if (ignoreTop.has(top)) return true;
  if (
    base === ".DS_Store" ||
    base === "Thumbs.db" ||
    base.startsWith("._") ||
    base.startsWith(".__") ||
    base.includes("..__")
  ) {
    return true;
  }
  if (base === ".env") return true;
  if (base.startsWith(".env.")) {
    const suffix = base.slice(5).toLowerCase();
    const keep = new Set(["example", "sample", "template", "defaults"]);
    if (
      !keep.has(suffix) &&
      !suffix.endsWith(".example") &&
      !suffix.endsWith(".sample") &&
      !suffix.endsWith(".template")
    ) {
      return true;
    }
  }
  if (rel === ".relay/config.json" || rel === ".relay.json" || rel === ".relayrc" || rel === ".relayrc.json") {
    return true;
  }
  return false;
}

function globToRegExp(pattern, { anchored = false, dirOnly = false, basenameOnly = false } = {}) {
  const normalized = pattern.replace(/\\/g, "/");
  let out = "";
  for (let i = 0; i < normalized.length; i++) {
    const ch = normalized[i];
    if (ch === "*") {
      if (normalized[i + 1] === "*") {
        out += ".*";
        i++;
      } else {
        out += "[^/]*";
      }
      continue;
    }
    if (ch === "?") {
      out += "[^/]";
      continue;
    }
    if ("\\.[]{}()+-^$|".includes(ch)) {
      out += `\\${ch}`;
      continue;
    }
    out += ch;
  }

  let prefix = anchored ? "^" : basenameOnly ? "(^|.*/)" : "^(?:.*/)?";
  let suffix = dirOnly ? "(?:/.*)?$" : "$";
  return new RegExp(`${prefix}${out}${suffix}`);
}

async function loadRelayIgnore(rootDir) {
  const ignorePath = path.join(rootDir, ".relayignore");
  let raw = "";
  try {
    raw = await fsp.readFile(ignorePath, "utf8");
  } catch {
    return { rules: [], cacheKey: "default" };
  }

  const rules = [];
  for (const rawLine of raw.split(/\r?\n/)) {
    const trimmed = rawLine.trim();
    if (!trimmed || trimmed.startsWith("#")) continue;
    const negated = trimmed.startsWith("!");
    let pattern = negated ? trimmed.slice(1).trim() : trimmed;
    if (!pattern) continue;
    const dirOnly = pattern.endsWith("/");
    if (dirOnly) pattern = pattern.slice(0, -1);
    const anchored = pattern.startsWith("/");
    if (anchored) pattern = pattern.slice(1);
    const basenameOnly = !pattern.includes("/");
    rules.push({
      negated,
      regex: globToRegExp(pattern, { anchored, dirOnly, basenameOnly }),
    });
  }

  const stat = await fsp.stat(ignorePath);
  return {
    rules,
    cacheKey: `${Math.floor(stat.mtimeMs)}:${Buffer.byteLength(raw)}`,
  };
}

function shouldIgnore(rel, relayIgnore) {
  let ignored = defaultIgnore(rel);
  for (const rule of relayIgnore.rules) {
    if (!rule.regex.test(rel)) continue;
    ignored = !rule.negated;
  }
  return ignored;
}

async function walkFiles(rootDir, relayIgnore) {
  const files = [];
  async function walk(dir) {
    const ents = await fsp.readdir(dir, { withFileTypes: true });
    for (const e of ents) {
      const abs = path.join(dir, e.name);
      const rel = path.relative(rootDir, abs).split(path.sep).join("/");
      if (rel === "" || shouldIgnore(rel, relayIgnore)) {
        if (e.isDirectory()) continue;
        continue;
      }
      if (e.isDirectory()) await walk(abs);
      else if (e.isFile()) files.push({ abs, rel });
    }
  }
  await walk(rootDir);
  return files;
}

async function sha256File(absPath) {
  return new Promise((resolve, reject) => {
    const h = crypto.createHash("sha256");
    const s = fs.createReadStream(absPath);
    s.on("error", reject);
    s.on("data", (d) => h.update(d));
    s.on("end", () => resolve(h.digest("hex")));
  });
}

async function buildManifest(rootDir) {
  const relayIgnore = await loadRelayIgnore(rootDir);
  const list = await walkFiles(rootDir, relayIgnore);
  list.sort((a, b) => a.rel.localeCompare(b.rel));
  const cache = loadManifestCache(rootDir, relayIgnore.cacheKey);
  const nextCache = {};
  const manifest = [];
  let reused = 0;
  let hashed = 0;
  for (const f of list) {
    const st = await fsp.stat(f.abs);
    // Tar headers use whole-second precision. Normalize here so the server can
    // use a fast size+mtime comparison on the next push instead of hashing
    // every file again.
    const rawMtime = st.mtimeMs || st.mtime.getTime();
    const mtime = Math.floor(rawMtime / 1000) * 1000;
    let sh = "";
    const cached = cache[f.rel];
    if (cached && cached.size === st.size && cached.rawMtime === rawMtime && cached.sha) {
      sh = cached.sha;
      reused++;
    } else {
      sh = await sha256File(f.abs);
      hashed++;
    }
    nextCache[f.rel] = { size: st.size, mtime, rawMtime, sha: sh };
    manifest.push({
      Path: f.rel,
      Size: st.size,
      Mtime: mtime,
      Sha256: sh,
      HashAlgo: "sha256",
      Hash: sh,
    });
  }
  saveManifestCache(rootDir, relayIgnore.cacheKey, nextCache);
  return { manifest, reused, hashed, ignoreRules: relayIgnore.rules.length };
}

function workspaceFingerprintFromManifest(manifest) {
  const h = crypto.createHash("sha256");
  const sorted = [...manifest].sort((a, b) =>
    String(a.Path || "").localeCompare(String(b.Path || "")),
  );
  for (const file of sorted) {
    h.update(String(file.Path || ""));
    h.update("\0");
    h.update(String(file.Hash || file.Sha256 || ""));
    h.update("\0");
  }
  return h.digest("hex").slice(0, 16);
}

// â”€â”€â”€ Usage / help â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€

function printHelp() {
  console.log(`
${c.bold}relay${c.reset} - Relay deploy CLI

${c.bold}USAGE${c.reset}
  relay <command> [flags]

${c.bold}TRANSPORT FLAGS${c.reset} (global, apply to all commands)
  --socket <path>          Unix socket path  [env: RELAY_SOCKET]
  --url    <url>           HTTP(S) base URL   [env: RELAY_URL,   default: https://127.0.0.1:8080]
  --token  <token>         Auth token        [env: RELAY_TOKEN] (not needed with --socket)

${c.bold}COMMANDS${c.reset}
  ${c.cyan}login${c.reset} [hostname or URL]      Sign in (--no-browser prints the link)
  ${c.cyan}logout${c.reset}                       End the current session
  ${c.cyan}init${c.reset}                         Write .relay.json with current flag values
    --engine <docker|station>    Runtime engine (default: docker)
  ${c.cyan}deploy${c.reset}                       Sync workspace and build + roll out
    --app   --env  --branch  --dir
    --engine <docker|station>    Override the lane engine for this deploy
    --protocol <tcp|udp|tcp+udp|turn|worker>  Docker service without HTTP routing
    --host-port <port>       Public port on the Docker host
    --service-port <port>    Container listener (also passed as PORT)
    --mode <port|traefik>    HTTP routing
    --hostname <app.example.com>  Set public HTTPS hostname (alias --public-host)
    --no-prompt                   Skip the optional hostname prompt
    --switch-mode            Stop the lane and clear HTTP hostnames to switch
                             between HTTP and tcp/udp/turn/worker
    --install-cmd  --build-cmd  --start-cmd
    --stream                 Stream build logs until complete
    --replicas <n>           Containers per release (load-balanced, 1-16)
    --variant <name>         Ship as a production variant next to the live release
    --weight <percent>       Share of new visitors the variant gets (sticky per visitor)

  ${c.cyan}scale${c.reset} <n>                    Run n load-balanced replicas (zero-downtime)
    --app  --env  --branch

  ${c.cyan}variants${c.reset} [list|feedback]       Variant traffic, errors, latency and feedback
  ${c.cyan}variants weight${c.reset} <name> <percent>
  ${c.cyan}variants promote${c.reset} <name>        Make a variant the live release
  ${c.cyan}variants rm${c.reset} <name>             Stop a variant (visitors fall back to control)
  ${c.cyan}variants reshuffle${c.reset}             Reassign every visitor under current weights
    Preview any variant with ?__relay_variant=<name>

  ${c.cyan}status${c.reset}                       Latest deploy for an app/env/branch
    --app  --env  --branch

  ${c.cyan}logs${c.reset}                         Stream the running app's logs
    --target <name>          Another container, such as a service or proxy
    --tail   <n>             Lines to start with (default 200)
  ${c.cyan}logs${c.reset} <deploy-id>             Print or stream logs for a deploy
    --no-stream              Print logs without streaming (fetch & exit)

  ${c.cyan}cancel${c.reset} <deploy-id>           Cancel an active server build

  ${c.cyan}list${c.reset}                         List recent deploys
    --app                    Filter by app name
    --limit  <n>             Max rows (default 20)

  ${c.cyan}projects${c.reset}                     List projects and their environments

  ${c.cyan}rollback${c.reset}                     Roll back to previous image or another lane
    --app  --env  --branch  [--from-env ENV]  [--from-branch BRANCH]

  ${c.cyan}lane delete${c.reset}                  Delete a lane and all lane data
    --app  --env  --branch

  ${c.cyan}start${c.reset} / ${c.cyan}stop${c.reset} / ${c.cyan}restart${c.reset}       Control a running container
    --app  --env  --branch

  ${c.cyan}secrets list${c.reset}                 List secret keys
    --app  --env  --branch
  ${c.cyan}secrets add${c.reset}  --key K --value V   Add / update a secret
  ${c.cyan}secrets rm${c.reset}   --key K             Remove a secret

  ${c.cyan}plugin list${c.reset}                         List installed buildpack plugins
  ${c.cyan}plugin search${c.reset} [query]               Search the plugin catalog
  ${c.cyan}plugin install${c.reset} <file.json>          Install a buildpack plugin
  ${c.cyan}plugin install-url${c.reset} <https-url>      Install a remote buildpack plugin
    --sha256 <hex>               Verify the downloaded plugin JSON before install
  ${c.cyan}plugin remove${c.reset}  <name>               Remove a buildpack plugin

  ${c.cyan}station${c.reset}                     Runtime diagnostics and local migration (station --help)
  ${c.cyan}bench${c.reset}                       Benchmark on a disposable Linux host (bench --help)
  ${c.cyan}stack plan|deploy${c.reset}           Plan or deploy relay.stack.json in dependency order
  ${c.cyan}db status${c.reset}                    List database companions for a lane
    --app  --env  --branch
  ${c.cyan}db logs${c.reset}  [--name <svc>]       Stream logs from a database companion
    --app  --env  --branch
  ${c.cyan}db restart${c.reset}  [--name <svc>]    Restart a database companion container
    --app  --env  --branch
  ${c.cyan}db backup${c.reset}  [--name <svc>]     Back up a PostgreSQL companion now
  ${c.cyan}db backups${c.reset}                   List backups (daily ones are automatic)
  ${c.cyan}db restore${c.reset}  <id> [--yes]      Replace the data with a backup
  ${c.cyan}db download${c.reset} <id> [--out <file>]  Save a backup to this computer
  ${c.cyan}db delete-backup${c.reset} <id> [--yes]

  ${c.cyan}version${c.reset}                      Show relay, relayd, and station versions
  ${c.cyan}doctor${c.reset}                       Check client, agent, Docker, domains, and TLS

  ${c.cyan}agent install${c.reset}                Download relayd + station binaries for this platform
    --version <v>            Pin a release version (default: latest)
    --beta                   Newest beta instead (also for agent update)
    --dir     <path>         Install directory (default: where the relayd service runs, else ~/.relay/bin)
  ${c.cyan}agent update${c.reset}                 Update relayd + station to latest release
  ${c.cyan}agent status${c.reset}                 Show installed agent version and path
`);
}

// â”€â”€â”€ Main â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€

async function main() {
  const args = parseArgs(process.argv.slice(2));
  let cmd = args._[0];
  if (cmd === "station") return require("./station-tools").run(args);
  if (cmd === "bench") return require("./bench").run(args);

  // Allow positional env/branch shorthands for deploy-family commands:
  //   relay deploy dev           → --env dev
  //   relay deploy dev main      → --env dev --branch main
  //   relay status prod          → --env prod
  //   relay rollback prod main   → --env prod --branch main
  //   etc.
  const ENV_POSITIONAL_CMDS = new Set([
    "deploy", "status", "rollback", "start", "stop", "restart", "list", "pull",
  ]);
  if (ENV_POSITIONAL_CMDS.has(cmd)) {
    if (args._[1] && !args.env) args.env = args._[1];
    if (args._[2] && !args.branch) args.branch = args._[2];
  }
  if (args.env) args.env = normalizeLaneEnv(args.env);
  if (args["from_env"] && !args["from-env"]) args["from-env"] = args["from_env"];
  if (args["from-env"]) args["from-env"] = normalizeLaneEnv(args["from-env"]);

  if (!cmd && args.version === "true") {
    cmd = "version";
  }

  if (!cmd || args.help === "true" || args.h === "true") {
    printHelp();
    process.exit(0);
  }

  if (cmd === "version") {
    const installDir = agentInstallDir(args.dir);
    const ext = process.platform === "win32" ? ".exe" : "";
    const vf = path.join(installDir, ".relay-version");

    let installed = "";
    try {
      installed = (await fsp.readFile(vf, "utf8")).trim();
    } catch {}

    let latest = "";
    try {
      latest = await fetchLatestReleaseTag();
    } catch (e) {
      warn(`Could not fetch latest release: ${e.message}`);
    }

    console.log(`\n${c.bold}Relay Versions${c.reset}\n`);
    console.log(`  relay CLI           ${c.green}${CLI_VERSION}${c.reset}`);
    console.log(
      `  relayd (installed)  ${installed ? `${c.green}${installed}${c.reset}` : `${c.yellow}not installed${c.reset}`}`,
    );
    if (latest) {
      console.log(`  relayd (latest)     ${c.cyan}${latest}${c.reset}`);
      if (isOlderVersion(CLI_VERSION, latest)) {
        warn("Relay CLI is behind the latest release. Run npm install -g @relay-org/relay@latest");
      }
      if (installed && isOlderVersion(installed, latest)) {
        console.log(
          `  relayd status       ${c.yellow}outdated${c.reset}  ${c.dim}(run: relay agent update)${c.reset}`,
        );
      } else if (installed) {
        console.log(`  relayd status       ${c.green}up to date${c.reset}`);
      }
    }

    const relaydPath = path.join(installDir, `relayd${ext}`);
    const stationPath = path.join(installDir, `station${ext}`);
    const relaydBinaryVersion = readBinaryVersion(relaydPath);
    const stationBinaryVersion = readBinaryVersion(stationPath);
    if (relaydBinaryVersion)
      console.log(
        `  relayd binary       ${c.dim}${relaydBinaryVersion}${c.reset}`,
      );
    if (stationBinaryVersion)
      console.log(
        `  station binary      ${c.dim}${stationBinaryVersion}${c.reset}`,
      );

    try {
      const transport = resolveTransport(args);
      const serverVersion = await apiJSON(transport, "GET", "/api/version");
      if (serverVersion && serverVersion.version) {
        console.log(
          `  relayd (server)     ${c.green}${serverVersion.version}${c.reset}`,
        );
      }
      if (serverVersion && serverVersion.station_version) {
        console.log(
          `  station (server)    ${c.dim}${serverVersion.station_version}${c.reset}`,
        );
      }
    } catch {
      // Optional; relay version should still work without server connectivity.
    }

    console.log("");
    process.exit(0);
  }

  // â”€â”€ init â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€
  if (cmd === "doctor") {
    const installDir = agentInstallDir(args.dir);
    const ext = process.platform === "win32" ? ".exe" : "";
    const relaydPath = path.join(installDir, `relayd${ext}`);
    const stationPath = path.join(installDir, `station${ext}`);

    let transport = null;
    let transportError = "";
    try {
      transport = resolveTransport(args);
    } catch (e) {
      transportError = e.message;
    }

    console.log(`\n${c.bold}Relay Doctor${c.reset}\n`);
    printDoctorCheck(
      "relayd binary",
      fs.existsSync(relaydPath)
        ? { status: "ok", summary: "installed", detail: relaydPath }
        : {
            status: "warn",
            summary: "not installed",
            detail: relaydPath,
            hint: "Run relay agent install on this machine if it should host relayd.",
          },
    );
    printDoctorCheck(
      "station binary",
      fs.existsSync(stationPath)
        ? { status: "ok", summary: "installed", detail: stationPath }
        : { status: "info", summary: "not installed", detail: stationPath },
    );

    if (transport?.kind === "socket") {
      try {
        fs.accessSync(
          transport.socketPath,
          fs.constants.R_OK | fs.constants.W_OK,
        );
        printDoctorCheck("local socket", {
          status: "ok",
          summary: "read/write access confirmed",
          detail: transport.socketPath,
        });
      } catch (e) {
        printDoctorCheck("local socket", {
          status: "error",
          summary: "socket is not accessible",
          detail: `${transport.socketPath}: ${e.message}`,
          hint: "Check RELAY_SOCKET, relayd startup, and filesystem permissions.",
        });
      }
    } else if (transportError) {
      printDoctorCheck("transport", {
        status: "warn",
        summary: "transport is not configured",
        detail: transportError,
        hint: "Run relay init or pass --url/--token or --socket before using relay doctor against a server.",
      });
    }

    if (transport && isLocalTransport(transport)) {
      const docker = commandOutput("docker", [
        "version",
        "--format",
        "{{.Server.Version}}",
      ]);
      printDoctorCheck(
        "local docker",
        docker.ok
          ? { status: "ok", summary: "daemon reachable", detail: docker.text }
          : {
              status: "warn",
              summary: "daemon unavailable",
              detail: docker.text,
              hint: "If this machine runs relayd, start Docker and confirm the current user can access it.",
            },
      );
    }

    if (!transport) {
      console.log("");
      process.exit(transportError ? 1 : 0);
    }

    try {
      const health = await rawRequest(transport, "GET", "/health");
      printDoctorCheck(
        "agent health",
        health.status < 400
          ? {
              status: "ok",
              summary: "agent responded",
              detail: `HTTP ${health.status}`,
            }
          : {
              status: "error",
              summary: "agent health failed",
              detail: `HTTP ${health.status}`,
              hint: "Confirm relayd is running and the transport points to the right host or socket.",
            },
      );
    } catch (e) {
      printDoctorCheck("agent health", {
        status: "error",
        summary: "agent is unreachable",
        detail: e.message,
        hint: "Confirm relayd is running, the socket exists, or the URL/token are correct.",
      });
      console.log("");
      process.exit(1);
    }

    try {
      const version = await apiJSON(transport, "GET", "/api/version");
      if (version?.version) {
        printDoctorCheck("server version", {
          status: "ok",
          summary: version.version,
        });
      }
    } catch (e) {
      printDoctorCheck("server version", {
        status: "warn",
        summary: "could not load",
        detail: e.message,
      });
    }

    try {
      const doctor = await apiJSON(transport, "GET", "/api/doctor");
      if (doctor?.http_addr) {
        console.log(`\n${c.bold}Server Surface${c.reset}`);
        console.log(
          `  http addr           ${c.dim}${doctor.http_addr}${c.reset}`,
        );
        if (doctor.socket_path)
          console.log(
            `  socket path         ${c.dim}${doctor.socket_path}${c.reset}`,
          );
        if (doctor.base_domain)
          console.log(
            `  base domain         ${c.dim}${doctor.base_domain}${c.reset}`,
          );
        if (doctor.dashboard_host)
          console.log(
            `  dashboard host      ${c.dim}${doctor.dashboard_host}${c.reset}`,
          );
        if (doctor.managed_example_url)
          console.log(
            `  managed URL         ${c.dim}${doctor.managed_example_url}${c.reset}`,
          );
        if (doctor.webhook_url)
          console.log(
            `  webhook URL         ${c.dim}${doctor.webhook_url}${c.reset}`,
          );
      }
      if (doctor?.checks) {
        console.log(`\n${c.bold}Server Checks${c.reset}`);
        for (const key of [
          "data_dir",
          "secret_key",
          "docker",
          "socket",
          "acme",
          "dashboard_host",
          "base_domain",
          "caddy_proxy",
          "webhook",
        ]) {
          if (doctor.checks[key]) {
            printDoctorCheck(
              key.replaceAll("_", " "),
              doctor.checks[key],
            );
          }
        }
      }
    } catch (e) {
      printDoctorCheck("server doctor", {
        status: "warn",
        summary: "doctor endpoint unavailable",
        detail: e.message,
        hint: "Update relayd if this server is older than the new doctor endpoint.",
      });
    }

    console.log("");
    process.exit(0);
  }

  if (cmd === "init") {
    const cfgPath = path.join(process.cwd(), ".relay.json");
    const hasFlags = args.url || args.socket || args.token || args.app;
    if (hasFlags) {
      // Non-interactive: save whatever flags were passed.
      const cfgOut = {};
      if (args.socket || process.env.RELAY_SOCKET)
        cfgOut.socket = args.socket || process.env.RELAY_SOCKET;
      if (args.url || process.env.RELAY_URL) {
        cfgOut.url = parseServerUrl(args.url || process.env.RELAY_URL);
        if (normalizeServerUrl(loadRelayConfig().data.url) !== cfgOut.url) cfgOut.token = undefined;
      }
      if (args.token || process.env.RELAY_TOKEN)
        cfgOut.token = args.token || process.env.RELAY_TOKEN;
      if (args.app || process.env.RELAY_APP)
        cfgOut.app = args.app || process.env.RELAY_APP;
      if (args.env || process.env.RELAY_ENV)
        cfgOut.env = args.env || process.env.RELAY_ENV || "preview";
      if (args.branch || process.env.RELAY_BRANCH)
        cfgOut.branch = args.branch || process.env.RELAY_BRANCH || "main";
      if (args.engine || process.env.RELAY_ENGINE)
        cfgOut.engine = args.engine || process.env.RELAY_ENGINE;
      if (args.dir) cfgOut.dir = args.dir;
      saveRelayConfig(cfgOut, process.cwd());
      ok(`Wrote ${cfgPath}`);
    } else {
      // Interactive wizard.
      if (!process.stdin.isTTY)
        die(
          "No flags given and stdin is not a TTY. Pass --app, --url, --token etc.",
        );
      await runSetupWizard(args, cfgPath);
    }
    process.exit(0);
  }

  // â”€â”€ projects â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€
  // ── login ─────────────────────────────────────────────────────────────────────
  if (cmd === "login") {
    const existingConfig = loadRelayConfig(process.cwd());
    const existingCfg = existingConfig.data || {};
    const explicitLoginUrl = args.url || args._[1] || process.env.RELAY_URL || "";
    const defaultLoginUrl = existingCfg.url || "https://127.0.0.1:8080";
    const rawServerUrl =
      explicitLoginUrl ||
      (process.stdin.isTTY
        ? await prompt("Server URL", defaultLoginUrl)
        : defaultLoginUrl);
    const serverUrl = parseServerUrl(rawServerUrl);
    // Start the local callback server on a random port (port 0 lets the OS
    // pick a free one).  Using a single server avoids the TOCTOU race of the
    // old probe-close-rebind pattern.
    const callbackSrv = http.createServer();
    await new Promise((resolve, reject) => {
      callbackSrv.once("error", reject);
      callbackSrv.listen(0, "127.0.0.1", resolve);
    });
    const callbackPort = callbackSrv.address().port;
    let callbackResponse;
    let timer;
    const authCodePromise = new Promise((resolve, reject) => {
      timer = setTimeout(() => reject(new Error("login timed out")), 300000);
      callbackSrv.once("error", reject);
      callbackSrv.on("request", (req, res) => {
        const u = new URL("http://127.0.0.1" + (req.url.startsWith("/") ? req.url : "/"));
        const code = u.searchParams.get("code");
        if (req.method !== "GET" || u.pathname !== "/callback" || !code || callbackResponse) {
          res.writeHead(404).end();
          return;
        }
        res.setHeader("Connection", "close");
        callbackResponse = res;
        resolve(code);
      });
    });

    const loginUrl = `${serverUrl}/dashboard/?cli=1&port=${callbackPort}`;
    console.log(`\n  ${c.bold}Sign in with your browser${c.reset}`);
    console.log(`  ${c.dim}Server:${c.reset} ${c.cyan}${serverUrl}${c.reset}`);
    console.log(
      `  ${c.dim}Login link:${c.reset}  ${c.cyan}${loginUrl}${c.reset}\n`,
    );
    if (!args["no-browser"]) openInBrowser(loginUrl);
    const authCode = await authCodePromise.finally(() => {
      clearTimeout(timer);
      callbackSrv.close();
      callbackSrv.closeIdleConnections?.();
    });

    // Exchange one-time code for a bearer token.
    let tokenResp;
    try {
      tokenResp = await apiJSON(
        { kind: "http", baseUrl: serverUrl, token: "" },
        "POST",
        "/api/auth/cli/exchange",
        { code: authCode },
      );
    } catch (e) {
      callbackResponse.writeHead(502).end("Login failed. See the terminal.");
      throw e;
    }
    if (!tokenResp?.token) {
      callbackResponse.writeHead(401).end("Login failed. See the terminal.");
      throw new Error(tokenResp?.error || "Login failed. No token returned.");
    }

    setServerSession(serverUrl, {
      token: tokenResp.token,
      username: tokenResp.username || "",
      role: tokenResp.role || "",
    });
    const repositoryRoot = findRepositoryRoot(process.cwd()) ||
      (fs.existsSync(path.resolve("relay.json")) || fs.existsSync(path.resolve(".relay/config.json")) ? process.cwd() : null);
    let projectBinding = "";
    if (repositoryRoot) {
      const bindingDir = existingConfig.path
        ? path.basename(existingConfig.path) === "config.json" &&
          path.basename(path.dirname(existingConfig.path)) === ".relay"
          ? path.dirname(path.dirname(existingConfig.path))
          : path.dirname(existingConfig.path)
        : repositoryRoot;
      projectBinding = saveRelayConfig(
        { url: serverUrl, token: undefined, socket: undefined },
        bindingDir,
      );
    } else if (
      existingConfig.path &&
      path.dirname(existingConfig.path) === path.resolve(process.cwd()) &&
      path.resolve(process.cwd()) !== path.resolve(os.homedir())
    ) {
      projectBinding = saveRelayConfig(
        { url: serverUrl, token: undefined, socket: undefined },
        process.cwd(),
      );
    }
    const savedPath = projectBinding
      ? `session saved for ${serverUrl}; project bound in ${projectBinding}`
      : `session saved for ${serverUrl} in ~/.relay-state.json`;
    ok(
      `Logged in as ${c.bold}${tokenResp.username}${c.reset} (${tokenResp.role})  →  ${savedPath}`,
    );
    callbackResponse.writeHead(200, { "Content-Type": "text/html", "Cache-Control": "no-store" });
    callbackResponse.end(renderCLILoginCallbackPage(tokenResp.username, tokenResp.role));
    return;
  }

  // ── logout ────────────────────────────────────────────────────────────────────
  if (cmd === "logout") {
    const { transport } = await resolveOrSetup(args);
    try {
      await apiJSON(transport, "DELETE", "/api/auth/session");
      if (transport.kind === "http") {
        deleteServerSession(transport.baseUrl);
      }
      ok("Logged out");
    } catch (e) {
      die(e.message);
    }
    process.exit(0);
  }

  // ── pull ──────────────────────────────────────────────────────────────────────
  if (cmd === "pull") {
    const { transport, resolved } = await resolveOrSetup(args, {
      needDeploy: true,
    });
    const { app, env, branch, dir } = resolved;
    const rootDir = path.resolve(dir || ".");
    const baseUrl =
      transport.kind === "http" ? transport.baseUrl : "http://localhost";
    const pullSpinner = createSpinner("pulling workspace from server");
    pullSpinner.start();
    try {
      const pullPath = `/api/sync/pull/${encodeURIComponent(app)}/${encodeURIComponent(env)}/${encodeURIComponent(branch)}`;
      const wsVersion = await new Promise((resolve, reject) => {
        const parsed = new URL(pullPath, baseUrl);
        const mod = parsed.protocol === "https:" ? require("https") : http;
        const headers = transport.token
          ? { "X-Relay-Token": transport.token }
          : {};
        mod
          .get(
            {
              hostname: parsed.hostname,
              port: parsed.port,
              path: parsed.pathname,
              headers,
            },
            (res) => {
              const version = res.headers["x-workspace-version"] || "";
              const chunks = [];
              res.on("data", (chunk) => chunks.push(chunk));
              res.on("end", () => {
                const buf = Buffer.concat(chunks);
                let offset = 0,
                  fileCount = 0;
                const fsSync = require("fs");
                while (offset + 512 <= buf.length) {
                  const nameRaw = buf
                    .slice(offset, offset + 100)
                    .toString("utf8")
                    .replace(/\0/g, "");
                  if (!nameRaw) break;
                  const size =
                    parseInt(
                      buf
                        .slice(offset + 124, offset + 136)
                        .toString("utf8")
                        .trim(),
                      8,
                    ) || 0;
                  offset += 512;
                  if (size > 0) {
                    const absPath = path.join(rootDir, ...nameRaw.split("/"));
                    fsSync.mkdirSync(path.dirname(absPath), {
                      recursive: true,
                    });
                    fsSync.writeFileSync(
                      absPath,
                      buf.slice(offset, offset + size),
                    );
                    fileCount++;
                  }
                  offset += Math.ceil(size / 512) * 512;
                }
                pullSpinner.stop(
                  true,
                  `${fileCount} file${fileCount === 1 ? "" : "s"} pulled`,
                );
                resolve(version);
              });
            },
          )
          .on("error", (e) => {
            pullSpinner.stop(false);
            reject(e);
          });
      });
      if (wsVersion) setWorkspaceVersion(baseUrl, app, env, branch, wsVersion);
      const pulledManifest = await buildManifest(rootDir);
      setWorkspaceLocalFingerprint(
        baseUrl,
        app,
        env,
        branch,
        workspaceFingerprintFromManifest(pulledManifest.manifest),
      );
      ok(`Workspace up to date  (version ${wsVersion || "unknown"})`);
    } catch (e) {
      die(e.message);
    }
    process.exit(0);
  }

  if (cmd === "projects") {
    const { transport } = await resolveOrSetup(args);
    try {
      const projects = await apiJSON(transport, "GET", "/api/projects");
      if (!projects.length) {
        info("No projects found");
        process.exit(0);
      }
      for (const p of projects) {
        console.log(`${c.bold}${p.name}${c.reset}`);
        for (const env of p.envs || []) {
          const status = env.latestDeploy?.status ?? "idle";
          const sc = statusColor(status);
          const location = env.stopped
            ? "offline"
            : directModes.has(env.mode)
              ? env.mode === "worker" ? "worker" : env.mode + ":" + env.host_port
            : env.public_host || env.host_port
              ? env.public_host || `port:${env.host_port}`
              : "no url";
          console.log(
            `  ${c.dim}${env.env}/${env.branch}${c.reset}  ${sc}${status}${c.reset}  ${c.dim}${location}${c.reset}`,
          );
        }
      }
    } catch (e) {
      die(e.message);
    }
    process.exit(0);
  }

  // â”€â”€ list â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€
  if (cmd === "list") {
    const { transport } = await resolveOrSetup(args);
    try {
      const deploys = await apiJSON(transport, "GET", "/api/deploys");
      const limit = Number(args.limit) || 20;
      let rows = Array.isArray(deploys) ? deploys : [];
      if (args.app) rows = rows.filter((d) => d.app === args.app);
      if (args.env) rows = rows.filter((d) => d.env === args.env);
      if (args.branch) rows = rows.filter((d) => d.branch === args.branch);
      rows = rows.slice(0, limit);
      if (!rows.length) {
        info("No deploys found");
        process.exit(0);
      }
      const idW = 10,
        appW = 18,
        envW = 8,
        brW = 16,
        stW = 10;
      const hdr = `${"ID".padEnd(idW)}  ${"APP".padEnd(appW)}  ${"ENV".padEnd(envW)}  ${"BRANCH".padEnd(brW)}  ${"STATUS".padEnd(stW)}  CREATED`;
      console.log(`${c.dim}${hdr}${c.reset}`);
      for (const d of rows) {
        const sc = statusColor(d.status);
        const created = d.created_at
          ? new Date(d.created_at).toLocaleString()
          : "";
        console.log(
          `${d.id.slice(0, 8).padEnd(idW)}  ${(d.app || "").padEnd(appW)}  ${(d.env || "").padEnd(envW)}  ${(d.branch || "").padEnd(brW)}  ${sc}${(d.status || "").padEnd(stW)}${c.reset}  ${c.dim}${created}${c.reset}`,
        );
      }
    } catch (e) {
      die(e.message);
    }
    process.exit(0);
  }

  // â”€â”€ status â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€
  if (cmd === "status") {
    const { transport, resolved } = await resolveOrSetup(args, {
      needDeploy: true,
    });
    try {
      const deploys = await apiJSON(transport, "GET", "/api/deploys");
      const match = deploys.find(
        (d) =>
          d.app === resolved.app &&
          d.env === resolved.env &&
          d.branch === resolved.branch,
      );
      if (!match) {
        warn(
          `No deploys found for ${resolved.app}/${resolved.env}/${resolved.branch}`,
        );
        process.exit(0);
      }
      const appState = await apiJSON(
        transport,
        "GET",
        `/api/apps/config?app=${encodeURIComponent(resolved.app)}&env=${encodeURIComponent(resolved.env)}&branch=${encodeURIComponent(resolved.branch)}`,
      );
      const appStopped = Boolean(appState?.Stopped ?? appState?.stopped);
      const sc = statusColor(match.status);
      console.log(
        `${c.bold}${match.app}${c.reset}  ${match.env}/${match.branch}`,
      );
      console.log(`  ID       ${c.dim}${match.id}${c.reset}`);
      console.log(`  Status   ${sc}${match.status}${c.reset}`);
      console.log(
        `  App      ${appStopped ? `${c.yellow}offline${c.reset}  ${c.dim}(image ready, start manually)${c.reset}` : `${c.green}online${c.reset}`}`,
      );
      if (match.created_at)
        console.log(
          `  Created  ${c.dim}${new Date(match.created_at).toLocaleString()}${c.reset}`,
        );
      if (match.started_at)
        console.log(
          `  Started  ${c.dim}${new Date(match.started_at).toLocaleString()}${c.reset}`,
        );
      if (match.ended_at)
        console.log(
          `  Ended    ${c.dim}${new Date(match.ended_at).toLocaleString()}${c.reset}`,
        );
      if (match.preview_url)
        console.log(`  URL      ${c.cyan}${match.preview_url}${c.reset}`);
      if (match.error)
        console.log(`  Error    ${c.red}${match.error}${c.reset}`);
    } catch (e) {
      die(e.message);
    }
    process.exit(0);
  }

  // â”€â”€ logs â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€
  if (cmd === "logs") {
    const deployId = args._[1];
    if (!deployId) {
      const { transport, resolved } = await resolveOrSetup(args, { needDeploy: true });
      const lane = new URLSearchParams({ app: resolved.app, env: resolved.env, branch: resolved.branch });
      try {
        const { targets = [], default_target: fallback } = await apiJSON(transport, "GET", `/api/runtime/logs/targets?${lane}`);
        const wanted = String(args.target || "").trim();
        const target = wanted
          ? targets.find((t) => [t.id, t.service, t.container, t.label].includes(wanted))
          : targets.find((t) => t.id === fallback) || targets[0];
        if (!target) {
          const names = targets.map((t) => t.service || t.label || t.id).join(", ");
          die(wanted && names ? `No log target "${wanted}". Available: ${names}` : `No logs for ${resolved.app}/${resolved.env}/${resolved.branch}. Is it running?`);
        }
        lane.set("target", target.id);
        lane.set("tail", args.tail != null ? String(args.tail) : "200");
        info(`Streaming logs for ${target.label || target.id}. For a build, use: relay logs <deploy-id>`);
        await streamSSELines(transport, `/api/runtime/logs/stream?${lane}`);
      } catch (e) {
        die(e.status === 404 ? `No lane ${resolved.app}/${resolved.env}/${resolved.branch} on this server.` : e.message);
      }
      process.exit(0);
    }
    const { transport } = await resolveOrSetup(args);
    try {
      if (!(args["no-stream"] === "true" || args["no-stream"] === true)) {
        info(`Streaming logs for ${deployId}`);
        const status = await streamLogsTransport(transport, deployId);
        const sc = statusColor(status);
        console.log(`\n${sc}${status || "done"}${c.reset}`);
      } else {
        const text = await apiJSON(transport, "GET", `/api/logs/${deployId}`);
        process.stdout.write(
          typeof text === "string" ? text : JSON.stringify(text, null, 2),
        );
      }
    } catch (e) {
      die(e.message);
    }
    process.exit(0);
  }

  // â”€â”€ rollback â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€
  if (cmd === "rollback") {
    const { transport, resolved } = await resolveOrSetup(args, {
      needDeploy: true,
    });
    const sourceEnv = normalizeLaneEnv(args["from-env"] || "");
    const sourceBranch = (args["from-branch"] || "").trim();
    if (!sourceEnv && sourceBranch) {
      die("--from-branch requires --from-env");
    }
    try {
      const payload = {
        app: resolved.app,
        env: resolved.env,
        branch: resolved.branch,
      };
      if (sourceEnv) {
        payload.source_env = sourceEnv;
        payload.source_branch = sourceBranch || resolved.branch;
      }
      const res = await apiJSON(transport, "POST", "/api/deploys/rollback", payload);
      ok(`Rollback queued  id=${res.id}`);
    } catch (e) {
      die(e.message);
    }
    process.exit(0);
  }

  // â”€â”€ start / stop / restart â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€
  if (cmd === "cancel") {
    const id = args._[1];
    if (!id || !/^[a-zA-Z0-9_-]+$/.test(id)) die("Usage: relay cancel <deploy-id>");
    const { transport } = await resolveOrSetup(args);
    await apiJSON(transport, "POST", "/api/deploys/cancel/" + id, {});
    ok("Cancellation requested for build " + id);
    return;
  }
  if (cmd === "stop" || cmd === "start" || cmd === "restart") {
    const { transport, resolved } = await resolveOrSetup(args, {
      needDeploy: true,
    });
    try {
      await apiJSON(transport, "POST", `/api/apps/${cmd}`, {
        app: resolved.app,
        env: resolved.env,
        branch: resolved.branch,
      });
      ok(`${cmd} sent for ${resolved.app}/${resolved.env}/${resolved.branch}`);
    } catch (e) {
      die(e.message);
    }
    process.exit(0);
  }

  // ── scale ──────────────────────────────────────────────────────────────
  if (cmd === "scale") {
    const replicas = parseInt(args._[1] || args.replicas, 10);
    if (!Number.isInteger(replicas) || replicas < 1 || replicas > 16) {
      die("usage: relay scale <1-16> [--app --env --branch]");
    }
    const { transport, resolved } = await resolveOrSetup(args, { needDeploy: true });
    try {
      const res = await apiJSON(transport, "POST", "/api/apps/scale", {
        app: resolved.app,
        env: resolved.env,
        branch: resolved.branch,
        replicas,
      });
      const lane = `${resolved.app}/${resolved.env}/${resolved.branch}`;
      if (res.deploy_id) {
        ok(`${lane} → ${res.replicas} replica(s); rolling out with zero downtime  id=${res.deploy_id}`);
      } else {
        ok(`${lane} → ${res.replicas} replica(s) (already running at that size, or applies on next deploy)`);
      }
    } catch (e) {
      die(e.message);
    }
    process.exit(0);
  }

  // ── variants (production experiments) ───────────────────────────────────
  if (cmd === "variants" || cmd === "variant") {
    const sub = args._[1] || "list";
    const { transport, resolved } = await resolveOrSetup(args, { needDeploy: true });
    const lane = { app: resolved.app, env: resolved.env, branch: resolved.branch };
    const post = (body) => apiJSON(transport, "POST", "/api/variants", { ...lane, ...body });
    try {
      if (sub === "list" || sub === "ls" || sub === "feedback") {
        const qs = `?app=${encodeURIComponent(lane.app)}&env=${encodeURIComponent(lane.env)}&branch=${encodeURIComponent(lane.branch)}&period=${encodeURIComponent(args.period || "7d")}`;
        const report = await apiJSON(transport, "GET", `/api/variants${qs}`);
        if (sub === "feedback") {
          const items = report.feedback || [];
          if (!items.length) info("No feedback yet. Apps can POST {vote|rating|comment} to /__relay/feedback.");
          for (const f of items) {
            const vote = f.vote > 0 ? "👍" : f.vote < 0 ? "👎" : "  ";
            const stars = f.rating ? "★".repeat(f.rating) : "";
            console.log(`  ${new Date(f.ts).toISOString().slice(0, 16)}  ${c.cyan}${f.variant.padEnd(12)}${c.reset} ${vote} ${stars} ${f.comment || ""}${f.page ? c.dim + "  " + f.page + c.reset : ""}`);
          }
          process.exit(0);
        }
        if (!report.supported) warn(report.unsupported);
        const rows = [{ name: "control", weight: report.control.weight, metrics: report.control.metrics }, ...(report.variants || [])];
        console.log(`  ${"VARIANT".padEnd(16)}${"WEIGHT".padEnd(9)}${"VISITORS".padEnd(10)}${"VIEWS".padEnd(9)}${"5XX%".padEnd(8)}${"P95".padEnd(9)}FEEDBACK`);
        for (const v of rows) {
          const m = v.metrics || {};
          const status = v.status && v.status !== "running" ? ` (${v.status})` : "";
          const fb = m.feedback ? `👍${m.thumbs_up} 👎${m.thumbs_down}${m.avg_rating ? ` ★${m.avg_rating.toFixed(1)}` : ""}` : "-";
          console.log(`  ${(v.name + status).padEnd(16)}${(Number(v.weight).toFixed(1) + "%").padEnd(9)}${String(m.visitors || 0).padEnd(10)}${String(m.page_views || 0).padEnd(9)}${(Number(m.error_rate || 0).toFixed(2)).padEnd(8)}${((m.p95_ms || 0) + "ms").padEnd(9)}${fb}`);
        }
        if (!(report.variants || []).length) {
          info(`No variants yet. Ship one with: relay deploy --variant <name> --weight 10`);
        }
        process.exit(0);
      }
      const name = args._[2] || args.name;
      if (sub === "weight") {
        const weight = Number(args._[3] ?? args.weight);
        if (!name || !Number.isFinite(weight)) die("usage: relay variants weight <name> <percent>");
        await post({ action: "weight", name, weight });
        ok(`variant ${name} now gets ${weight}% of new visitors (existing visitors keep their variant)`);
      } else if (sub === "rm" || sub === "remove") {
        if (!name) die("usage: relay variants rm <name>");
        await post({ action: "remove", name });
        ok(`variant ${name} removed; its visitors fall back to control`);
      } else if (sub === "promote") {
        if (!name) die("usage: relay variants promote <name>");
        const res = await post({ action: "promote", name });
        ok(`promoting ${name} to control  id=${res.deploy_id}`);
      } else if (sub === "reshuffle") {
        await post({ action: "reshuffle" });
        ok("all visitors will be reassigned under the current weights");
      } else {
        die(`unknown subcommand "${sub}" (list, feedback, weight, rm, promote, reshuffle)`);
      }
    } catch (e) {
      die(e.message);
    }
    process.exit(0);
  }

  // â”€â”€ secrets â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€
  if (cmd === "secrets") {
    const sub = args._[1];
    const { transport, resolved } = await resolveOrSetup(args, {
      needDeploy: true,
    });
    const qs = `?app=${encodeURIComponent(resolved.app)}&env=${encodeURIComponent(resolved.env)}&branch=${encodeURIComponent(resolved.branch)}`;

    if (!sub || sub === "list") {
      try {
        const secrets = await apiJSON(
          transport,
          "GET",
          `/api/apps/secrets${qs}`,
        );
        if (!secrets.length) {
          info("No secrets configured");
          process.exit(0);
        }
        for (const s of secrets) console.log(`  ${c.cyan}${s.key}${c.reset}`);
      } catch (e) {
        die(e.message);
      }
      process.exit(0);
    }

    if (sub === "add") {
      const key = args.key;
      const value = args.value;
      if (!key || !value)
        die(
          "Usage: relay secrets add --key KEY --value VALUE --app ... --env ... --branch ...",
        );
      try {
        await apiJSON(transport, "POST", "/api/apps/secrets", {
          app: resolved.app,
          env: resolved.env,
          branch: resolved.branch,
          key,
          value,
        });
        ok(`Secret ${key} saved`);
      } catch (e) {
        die(e.message);
      }
      process.exit(0);
    }

    if (sub === "rm" || sub === "remove") {
      const key = args.key || args._[2];
      if (!key)
        die(
          "Usage: relay secrets rm --key KEY --app ... --env ... --branch ...",
        );
      try {
        await apiJSON(
          transport,
          "DELETE",
          `/api/apps/secrets${qs}&key=${encodeURIComponent(key)}`,
        );
        ok(`Secret ${key} removed`);
      } catch (e) {
        die(e.message);
      }
      process.exit(0);
    }

    die(`Unknown secrets sub-command: ${sub}. Supported: list, add, rm`);
  }

  // â”€â”€ plugin â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€
  if (cmd === "plugin") {
    const sub = args._[1];
    const { transport } = await resolveOrSetup(args);

    if (sub === "list") {
      try {
        const plugins = await apiJSON(
          transport,
          "GET",
          "/api/plugins/buildpacks",
        );
        if (!Array.isArray(plugins) || !plugins.length) {
          info("No buildpack plugins installed");
          process.exit(0);
        }
        for (const p of plugins) {
          const kind = p.plan?.kind
            ? ` ${c.dim}(${p.plan.kind})${c.reset}`
            : "";
          const desc = p.description
            ? `  ${c.dim}${p.description}${c.reset}`
            : "";
          console.log(`  ${c.cyan}${p.name}${c.reset}${kind}${desc}`);
        }
      } catch (e) {
        die(e.message);
      }
      process.exit(0);
    }

    if (sub === "search") {
      const query = String(args._[2] || "").trim().toLowerCase();
      try {
        const catalog = await apiJSON(transport, "GET", "/api/plugins/catalog");
        const rows = (catalog || []).filter((item) => {
          if (!query) return true;
          const haystack = [
            item.name,
            item.description || "",
            ...((item.tags || []).map((tag) => String(tag))),
          ]
            .join(" ")
            .toLowerCase();
          return haystack.includes(query);
        });
        if (!rows.length) {
          info(query ? `No plugins matched "${query}"` : "No catalog plugins found");
          process.exit(0);
        }
        for (const item of rows) {
          const installed = item.installed
            ? ` ${c.green}[installed]${c.reset}`
            : "";
          const tags = Array.isArray(item.tags) && item.tags.length
            ? ` ${c.dim}${item.tags.join(", ")}${c.reset}`
            : "";
          console.log(`  ${c.cyan}${item.name}${c.reset}${installed}${tags}`);
          if (item.description) {
            console.log(`    ${c.dim}${item.description}${c.reset}`);
          }
          if (item.source_url) {
            console.log(`    ${c.dim}${item.source_url}${c.reset}`);
          }
        }
      } catch (e) {
        die(e.message);
      }
      process.exit(0);
    }

    if (sub === "install") {
      const ref = args.file || args._[2];
      if (!ref) die("Usage: relay plugin install <plugin.json>");
      let plugin;
      try {
        plugin = JSON.parse(await fsp.readFile(path.resolve(ref), "utf8"));
      } catch (e) {
        die(`Failed to read plugin file: ${e.message}`);
      }
      try {
        const res = await apiJSON(
          transport,
          "POST",
          "/api/plugins/buildpacks",
          plugin,
        );
        ok(`Installed buildpack plugin: ${res.name}`);
      } catch (e) {
        die(e.message);
      }
      process.exit(0);
    }

    if (sub === "install-url") {
      const sourceURL = String(args.url || args._[2] || "").trim();
      const sha256 = String(args.sha256 || "").trim().toLowerCase();
      if (!sourceURL) {
        die("Usage: relay plugin install-url <https-url> [--sha256 <hex>]");
      }
      try {
        const res = await apiJSON(
          transport,
          "POST",
          "/api/plugins/buildpacks/install-url",
          { url: sourceURL, sha256 },
        );
        ok(`Installed remote buildpack plugin: ${res.name}`);
      } catch (e) {
        die(e.message);
      }
      process.exit(0);
    }

    if (sub === "remove" || sub === "uninstall") {
      const name = args._[2];
      if (!name) die("Usage: relay plugin remove <name>");
      try {
        await apiJSON(
          transport,
          "DELETE",
          `/api/plugins/buildpacks/${encodeURIComponent(name)}`,
        );
        ok(`Removed buildpack plugin: ${name}`);
      } catch (e) {
        die(e.message);
      }
      process.exit(0);
    }

    die(
      "Unknown plugin sub-command. Supported: list, search [query], install <file>, install-url <https-url>, remove <name>",
    );
  }

  // ── db ─────────────────────────────────────────────────────────────────────
  if (cmd === "db") {
    const sub = args._[1];
    const { transport } = await resolveOrSetup(args);
    const app = args.app || "";
    const env = normalizeLaneEnv(args.env || "");
    const branch = args.branch || "";
    if (!app || !env || !branch) {
      die("relay db requires --app, --env, and --branch");
    }

    const backups = require("./db-backup");
    if (backups.COMMANDS.has(sub)) {
      try {
        await backups.run(sub, { args, transport, headers: tokenHeader(transport.token), lane: { app, env, branch }, apiJSON, prompt });
      } catch (e) {
        die(e.message);
      }
      process.exit(0);
    }

    // ── db status ─────────────────────────────────────────────────────────
    if (!sub || sub === "status") {
      try {
        const items = await apiJSON(
          transport,
          "GET",
          `/api/apps/companions?app=${encodeURIComponent(app)}&env=${encodeURIComponent(env)}&branch=${encodeURIComponent(branch)}`,
        );
        const dbItems = (items || []).filter((item) => {
          const t = (item.config?.type || "").toLowerCase();
          return t === "relaydb" || t === "postgres" || t === "mysql" || t === "mongo";
        });
        if (!dbItems.length) {
          info("No database companions configured for this lane.");
          process.exit(0);
        }
        for (const item of dbItems) {
          const cfg = item.config || {};
          const running = item.running;
          const statusLabel = running
            ? `${c.green}running${c.reset}`
            : `${c.dim}stopped${c.reset}`;
          console.log(
            `  ${c.cyan}${cfg.name}${c.reset}  ${c.dim}(${cfg.type}${cfg.version ? " " + cfg.version : ""})${c.reset}  ${statusLabel}`,
          );
          if (running) {
            console.log(`    container  ${c.dim}${running.container}${c.reset}`);
            console.log(`    env key    ${c.dim}${running.env_key}${c.reset}`);
          }
        }
      } catch (e) {
        die(e.message);
      }
      process.exit(0);
    }

    // ── db logs ───────────────────────────────────────────────────────────
    if (sub === "logs") {
      const svcName = (args.name || args._[2] || "db").trim();
      try {
        const targets = await apiJSON(
          transport,
          "GET",
          `/api/runtime/logs/targets?app=${encodeURIComponent(app)}&env=${encodeURIComponent(env)}&branch=${encodeURIComponent(branch)}`,
        );
        const list = targets?.targets || [];
        const match = list.find(
          (t) =>
            t.kind === "service" &&
            (t.service === svcName ||
              t.label?.toLowerCase().includes(svcName.toLowerCase())),
        );
        if (!match) {
          const available = list
            .filter((t) => t.kind === "service")
            .map((t) => t.service || t.label)
            .join(", ");
          die(
            available
              ? `No DB companion named "${svcName}". Available services: ${available}`
              : `No service companions found for ${app}/${env}/${branch}`,
          );
        }
        const tail = args.tail != null ? String(args.tail) : "200";
        const streamPath = `/api/runtime/logs/stream?app=${encodeURIComponent(app)}&env=${encodeURIComponent(env)}&branch=${encodeURIComponent(branch)}&target=${encodeURIComponent(match.id)}&tail=${tail}`;
        info(`Streaming logs for ${match.label || svcName}`);
        await streamSSELines(transport, streamPath);
      } catch (e) {
        die(e.message);
      }
      process.exit(0);
    }

    // ── db restart ────────────────────────────────────────────────────────
    if (sub === "restart") {
      const svcName = (args.name || args._[2] || "db").trim();
      try {
        await apiJSON(transport, "POST", "/api/apps/companions/restart", {
          app,
          env,
          branch,
          name: svcName,
        });
        ok(`Restarted ${svcName}`);
      } catch (e) {
        die(e.message);
      }
      process.exit(0);
    }

    die("Unknown db sub-command. Supported: status, logs [--name <svc>], restart [--name <svc>], backup [--name <svc>], backups, restore <id>, download <id> [--out <file>], delete-backup <id>");
  }

  // ── agent ──────────────────────────────────────────────────────────────────
  if (cmd === "agent") {
    const sub = args._[1];
    const beta = String(args.beta) === "true";

    const installDir = agentInstallDir(args.dir);

    function platformAsset() {
      const p = process.platform;
      const a = process.arch;
      if (p === "linux" && a === "x64")
        return { tarball: "relay-linux-amd64.tar.gz", zip: false };
      if (p === "linux" && a === "arm64")
        return { tarball: "relay-linux-arm64.tar.gz", zip: false };
      if (p === "darwin" && a === "x64")
        return { tarball: "relay-darwin-amd64.tar.gz", zip: false };
      if (p === "darwin" && a === "arm64")
        return { tarball: "relay-darwin-arm64.tar.gz", zip: false };
      if (p === "win32" && a === "x64")
        return { tarball: "relay-windows-amd64.zip", zip: true };
      die(
        `No prebuilt binary for ${p}/${a}. Build from source: https://github.com/Relay-CI/Relay`,
      );
    }

    async function installAgentRelease(version) {
      const asset = platformAsset();
      const downloadUrl = `https://github.com/Relay-CI/Relay/releases/download/${version}/${asset.tarball}`;
      const tmpFile = path.join(os.tmpdir(), asset.tarball);

      console.log(`\n${c.bold}Installing Relay agent ${version}${c.reset}\n`);
      info(`Platform : ${process.platform}/${process.arch}`);
      info(`Into     : ${installDir}`);
      console.log("");

      if (!writable(installDir)) {
        die(`Cannot write to ${installDir}. Run the command with sudo, or choose another place with --dir.`);
      }

      const dlSpinner = createSpinner(`Downloading ${asset.tarball}`);
      dlSpinner.start();
      try {
        await httpsDownload(downloadUrl, tmpFile);
      } catch (e) {
        dlSpinner.stop(false, e.message);
        die(`Download failed - does release ${version} exist on GitHub?`);
      }
      dlSpinner.stop(true);

      const exSpinner = createSpinner("Extracting");
      exSpinner.start();
      try {
        if (asset.zip) {
          const dest = installDir.replace(/'/g, "''");
          const tmp = tmpFile.replace(/'/g, "''");
          execSync(
            `powershell -NoProfile -Command "Expand-Archive -Force -Path '${tmp}' -DestinationPath '${dest}'"`,
            { stdio: "pipe" },
          );
        } else {
          execFileSync("tar", ["--no-same-owner", "-xzf", tmpFile, "-C", installDir], {
            stdio: "pipe",
          });
        }
        if (process.platform !== "win32") {
          for (const bin of ["relayd", "station"]) {
            const bp = path.join(installDir, bin);
            if (fs.existsSync(bp)) fs.chmodSync(bp, 0o755);
          }
        }
      } catch (e) {
        exSpinner.stop(false);
        die(`Extraction failed: ${e.message}`);
      }
      exSpinner.stop(true);

      const ext = process.platform === "win32" ? ".exe" : "";
      await fsp.writeFile(
        path.join(installDir, ".relay-version"),
        version,
        "utf8",
      );

      console.log("");
      ok(
        `relayd   ${c.dim}\u2192${c.reset} ${path.join(installDir, "relayd" + ext)}`,
      );
      ok(
        `station  ${c.dim}\u2192${c.reset} ${path.join(installDir, "station" + ext)}`,
      );

      const service = relaydService();
      if (service) {
        console.log("");
        if (path.dirname(service.bin) !== installDir) {
          warn(`The relayd service runs ${service.bin}, which was not updated. Install there with --dir ${path.dirname(service.bin)}`);
        } else {
          console.log(`${c.bold}Restart the service to use this version:${c.reset}`);
          console.log(`  ${c.cyan}sudo systemctl restart relayd${c.reset}\n`);
        }
        return;
      }

      console.log(`\n${c.bold}Add to PATH then start the agent:${c.reset}`);
      if (process.platform === "win32") {
        console.log(
          `  ${c.cyan}[Environment]::SetEnvironmentVariable("Path", $env:Path + ";${installDir}", "User")${c.reset}`,
        );
        console.log(`  ${c.cyan}relayd.exe${c.reset}`);
        console.log(
          `  ${c.dim}# if 8080 is busy: relayd.exe --port 9090${c.reset}`,
        );
      } else {
        const rc = process.env.SHELL?.includes("zsh")
          ? "~/.zshrc"
          : "~/.bashrc";
        console.log(
          `  ${c.cyan}echo 'export PATH="${installDir}:$PATH"' >> ${rc} && source ${rc}${c.reset}`,
        );
        console.log(`  ${c.cyan}relayd${c.reset}`);
        console.log(
          `  ${c.dim}# if 8080 is busy: relayd --port 9090${c.reset}`,
        );
      }
      console.log(
        `\n  Then in your project:  ${c.cyan}relay init${c.reset}  and  ${c.cyan}relay deploy --stream${c.reset}\n`,
      );
    }

    if (!sub || sub === "install") {
      let version = args.version || args.v;
      if (!version) {
        info("Fetching latest release...");
        try {
          version = await fetchLatestReleaseTag({ beta });
        } catch (e) {
          die(`Could not determine latest release: ${e.message}`);
        }
      }
      if (!version) die("Could not determine version. Pass --version v0.x.x");

      await installAgentRelease(version);
      process.exit(0);
    }

    if (sub === "update") {
      const vf = path.join(installDir, ".relay-version");
      let installed = "";
      try {
        installed = (await fsp.readFile(vf, "utf8")).trim();
      } catch {}

      let latest;
      try {
        latest = await fetchLatestReleaseTag({ beta });
      } catch (e) {
        die(`Could not check latest release: ${e.message}`);
      }

      if (installed && !isOlderVersion(installed, latest)) {
        ok(`Already up to date (${installed})`);
        process.exit(0);
      }

      if (installed) {
        info(`Updating ${installed} -> ${latest}`);
      } else {
        info(`Installing latest release ${latest}`);
      }
      await installAgentRelease(latest);
      process.exit(0);
    }

    if (sub === "status") {
      const vf = path.join(installDir, ".relay-version");
      const ext = process.platform === "win32" ? ".exe" : "";
      let installed = null;
      try {
        installed = (await fsp.readFile(vf, "utf8")).trim();
      } catch {}

      let latest = "";
      try {
        latest = await fetchLatestReleaseTag();
      } catch (e) {
        warn(`Could not fetch latest release: ${e.message}`);
      }

      const relaydPath = path.join(installDir, `relayd${ext}`);
      const stationPath = path.join(installDir, `station${ext}`);
      const relaydBinaryVersion = readBinaryVersion(relaydPath);
      const stationBinaryVersion = readBinaryVersion(stationPath);

      console.log(`\n${c.bold}Relay Agent${c.reset}\n`);
      console.log(`  Dir              ${c.dim}${installDir}${c.reset}`);
      console.log(
        `  Installed        ${installed ? `${c.green}${installed}${c.reset}` : `${c.yellow}not installed${c.reset}`}`,
      );
      if (latest) {
        console.log(`  Latest           ${c.cyan}${latest}${c.reset}`);
        if (installed && isOlderVersion(installed, latest)) {
          console.log(
            `  Update status    ${c.yellow}outdated${c.reset}  ${c.dim}(run: relay agent update)${c.reset}`,
          );
        } else if (installed) {
          console.log(`  Update status    ${c.green}up to date${c.reset}`);
        }
      }
      console.log(
        `  relayd binary    ${fs.existsSync(relaydPath) ? `${c.green}\u2713${c.reset}` : `${c.red}\u2717${c.reset}`}`,
      );
      if (relaydBinaryVersion) {
        console.log(
          `  relayd version   ${c.dim}${relaydBinaryVersion}${c.reset}`,
        );
      }
      console.log(
        `  station binary   ${fs.existsSync(stationPath) ? `${c.green}\u2713${c.reset}` : `${c.red}\u2717${c.reset}`}`,
      );
      if (stationBinaryVersion) {
        console.log(
          `  station version  ${c.dim}${stationBinaryVersion}${c.reset}`,
        );
      }
      console.log("");
      process.exit(0);
    }

    die(
      `Unknown agent sub-command: ${sub}. Supported: install, update, status`,
    );
  }

  // ── lane delete ───────────────────────────────────────────────────────────
  if (cmd === "lane" || cmd === "lanes") {
    const sub = String(args._[1] || "").toLowerCase();
    if (sub === "delete" || sub === "rm" || sub === "remove") {
      const { transport, resolved } = await resolveOrSetup(args, {
        needDeploy: true,
      });
      try {
        if (process.stdin.isTTY && !(args.yes === "true" || args.yes === true)) {
          const confirm = await prompt(
            `Permanently delete lane ${resolved.app}/${resolved.env}/${resolved.branch}?`,
            "yes",
          );
          if (!confirm.toLowerCase().startsWith("y")) {
            info("Cancelled");
            process.exit(0);
          }
          const typed = await prompt(
            `Type DELETE to confirm`,
            "",
          );
          if (String(typed || "").trim() !== "DELETE") {
            info("Cancelled: confirmation text did not match DELETE");
            process.exit(0);
          }
        }
        await apiJSON(transport, "POST", "/api/apps/delete-lane", {
          app: resolved.app,
          env: resolved.env,
          branch: resolved.branch,
          confirm: "DELETE",
        });
        ok(`Lane deleted ${resolved.app}/${resolved.env}/${resolved.branch}`);
      } catch (e) {
        die(e.message);
      }
      process.exit(0);
    }
    die("Usage: relay lane delete --app APP --env ENV --branch BRANCH [--yes]");
  }

  // â”€â”€ deploy â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€â”€
  if (cmd === "stack") {
    const { planStack, deployStack } = require("./stack");
    const action = args._[1];
    if (!["plan","deploy"].includes(action)) die("Usage: relay stack plan|deploy [--file relay.stack.json]");
    const file = path.resolve(args.file || "relay.stack.json");
    const plan = planStack(file);
    for (const {app,dir,flags,companions} of plan) {
      if (flags.hostname) await deploymentHost(flags,false);
      info([app, path.relative(process.cwd(),dir) || ".", flags.engine || "lane default",
        ...companions.map(s => s.name + " (" + s.type + ")")].join("  "));
    }
    if (action === "plan") return;
    const {transport,resolved} = await resolveOrSetup({...args,dir:path.dirname(file),app:plan[0].app},{needDeploy:true});
    return deployStack(plan, ({app,dir,flags,engineOverride}) => deployLane({
      ...flags, "no-prompt":args["no-prompt"], yes:args.yes, stack:true
    }, {transport,resolved:{...resolved,app,dir},engineOverride}));
  }
  if (cmd !== "deploy") {
    err(`Unknown command: ${c.bold}${cmd}${c.reset}`);
    printHelp();
    process.exit(1);
  }

  // Setup can populate args.engine from saved config. Only a flag overrides a lane.
  const engineOverride = args.engine;
  const { transport, resolved } = await resolveOrSetup(args, {
    needDeploy: true,
  });

  return deployLane(args, {transport, resolved, engineOverride});
}

async function deployLane(args, {transport, resolved, engineOverride}) {
  const {app, env, branch, dir = "."} = resolved;
  let previousLane;
  let projectsKnown = false;
  // ── Overwrite protection ───────────────────────────────────────────────────
  // If the project exists on the server but its repo_url doesn't match the
  // current git remote, only owners/admins may proceed.  Members/deployers are
  // blocked unless --force is set.
  if (!args.force || !engineOverride) {
    try {
      const projects = await apiJSON(transport, "GET", "/api/projects");
      projectsKnown = Array.isArray(projects);
      const serverProject = projectsKnown ? projects.find((p) => p.name === app) : null;
      previousLane = serverProject?.envs?.find(e => e.env === env && e.branch === branch);
      if (serverProject && !args.force) {
        let localRepoURL = "";
        try {
          localRepoURL = String(
            require("child_process").execSync("git remote get-url origin 2>/dev/null", { cwd: path.resolve(dir), stdio: "pipe" })
          ).trim();
        } catch {}

        const serverRepoURL = serverProject.repo_url || "";
        if (serverRepoURL && localRepoURL && serverRepoURL !== localRepoURL) {
          let role = "deployer";
          try {
            const me = await apiJSON(transport, "GET", "/api/auth/me");
            role = me.role || "deployer";
          } catch {}

          const canOverwrite = role === "owner" || role === "admin";
          if (!canOverwrite) {
            err(`Project ${c.bold}${app}${c.reset} is already associated with a different repository.`);
            err(`Server repo: ${c.dim}${serverRepoURL}${c.reset}`);
            err(`Your repo:   ${c.dim}${localRepoURL}${c.reset}`);
            err(`Only owners and admins can overwrite. Use ${c.dim}--force${c.reset} to bypass (owners/admins only).`);
            process.exit(1);
          }

          // Owner/admin: warn but proceed after confirmation.
          warn(`Project ${c.bold}${app}${c.reset} is linked to a different repo.`);
          warn(`Server: ${c.dim}${serverRepoURL}${c.reset}`);
          warn(`Local:  ${c.dim}${localRepoURL}${c.reset}`);
          if (process.stdin.isTTY) {
            const confirm = await prompt("Overwrite the existing project? (yes/no)", "no");
            if (!confirm.toLowerCase().startsWith("y")) {
              info("Cancelled. Pass --force to skip this prompt.");
              process.exit(0);
            }
          }
        }
      }
    } catch (e) {
      // Non-critical check — don't block deploy on lookup failures.
      if (e.status && e.status >= 500) warn(`Could not verify project ownership: ${e.message}`);
    }
  }
  const rootDir = path.resolve(dir);
  const cfg = await readJSONIfExists(path.join(rootDir, "relay.config.json"));
  const options = serviceOptions(args, cfg, previousLane);
  const {mode, host: hostPort, service: servicePort} = options;
  let switchMode = flagOn(args["switch-mode"]);
  const switchReason = modeSwitchReason(options, previousLane);
  if (switchReason && !switchMode) {
    const target = options.direct ? mode : (mode || "an HTTP app");
    if (process.stdin.isTTY && !process.env.CI && !args["no-prompt"]) {
      const answer = await prompt(`This lane ${switchReason}. Stop it, remove its HTTP hostnames and deploy as ${target}? (yes/no)`, "no");
      if (!answer.toLowerCase().startsWith("y")) {
        info("Cancelled. Nothing was uploaded.");
        process.exit(1);
      }
      switchMode = true;
    } else {
      die(`This lane ${switchReason}. Re-run with --switch-mode to stop it and deploy as ${target}.`);
    }
  }
  if (switchMode && options.direct && cfg?.readiness_path) warn("readiness_path is ignored for " + mode + " services");
  const route = options.direct ? {} : await deploymentHost(args, projectsKnown && process.stdin.isTTY && !process.env.CI && !args.force, prompt, previousLane);
  if (route.public_host) info("Public URL https://" + route.public_host);
  if (options.direct) info(mode === "worker" ? "Worker without public ports" : mode + " publishes directly on the Docker host without HTTP authentication");
  const localDefaults = await readJSONIfExists(
    path.join(rootDir, ".relay.json"),
  );

  const installCmd =
    args["install-cmd"] || localDefaults?.install_cmd || cfg?.install_cmd || "";
  const buildCmd =
    args["build-cmd"] || localDefaults?.build_cmd || cfg?.build_cmd || "";
  const startCmd =
    args["start-cmd"] || localDefaults?.start_cmd || cfg?.start_cmd || "";
  // Omit the engine so relayd uses current lane state, even if the lookup failed.
  const defaultEngine = args.engine || localDefaults?.engine || cfg?.engine;
  const engine = engineOverride ||
    (projectsKnown && !previousLane ? defaultEngine : undefined);

  const via =
    transport.kind === "socket"
      ? `socket:${transport.socketPath}`
      : transport.baseUrl;
  info(
    `deploying ${c.bold}${app}${c.reset}  env=${env} branch=${branch}  via ${c.dim}${via}${c.reset}`,
  );

  const totalStartedAt = nowMs();
  const manifestSpinner = createSpinner("hashing workspace");
  manifestSpinner.start();
  const manifestBuild = await buildManifest(rootDir);
  const manifest = manifestBuild.manifest;
  const localFingerprint = workspaceFingerprintFromManifest(manifest);
  manifestSpinner.stop(
    true,
    `files=${manifest.length} cached=${manifestBuild.reused} hashed=${manifestBuild.hashed}`,
  );

  // Read the locally-saved workspace version so the server can detect
  // whether someone else deployed since our last sync.
  const baseUrl = transport.kind === "http" ? transport.baseUrl : "";
  const baseVersion = args.force
    ? ""
    : getWorkspaceVersion(baseUrl, app, env, branch);
  const savedLocalFingerprint = getWorkspaceLocalFingerprint(
    baseUrl,
    app,
    env,
    branch,
  );
  const localChanged = Boolean(
    savedLocalFingerprint && savedLocalFingerprint !== localFingerprint,
  );

  const startSyncSession = async (baseVersionOverride) =>
    apiJSON(transport, "POST", "/api/sync/start", {
      app,
      branch,
      env,
      base_version: baseVersionOverride,
      local_changed: localChanged,
    });

  const syncStartSpinner = createSpinner(`sync start`);
  syncStartSpinner.start();
  let startResp;
  let syncStartCompleted = false;
  let syncStartSpinnerClosed = false;
  try {
    startResp = await startSyncSession(baseVersion);
    syncStartCompleted = true;
  } catch (e) {
    syncStartSpinner.stop(false);
    syncStartSpinnerClosed = true;
    // 409 = someone else deployed since our last pull
    if (
      e.status === 409 ||
      (e.message && e.message.includes("workspace behind"))
    ) {
      err(`Your workspace is behind the server.`);
      err(`Someone else deployed after your last sync.`);
      err(
        `Run:  ${c.bold}relay pull${c.reset}  to pull the latest files, then re-deploy.`,
      );
      if (process.stdin.isTTY && !args.force) {
        const confirm = await prompt(
          "Overwrite the server workspace with your local files anyway? (yes/no)",
          "no",
        );
        if (confirm.toLowerCase().startsWith("y")) {
          const retrySpinner = createSpinner("sync start (overwrite)");
          retrySpinner.start();
          try {
            startResp = await startSyncSession("");
            syncStartCompleted = true;
            retrySpinner.stop(true, `session=${startResp.session_id?.slice(0, 8)}`);
          } catch (retryErr) {
            retrySpinner.stop(false);
            die(retryErr.message);
          }
        } else {
          process.exit(1);
        }
      } else {
        err(`      (or use ${c.dim}--force${c.reset} to overwrite anyway)`);
        process.exit(1);
      }
    } else {
      die(e.message);
    }
  }
  if (syncStartCompleted && !syncStartSpinnerClosed) {
    syncStartSpinner.stop(true, `session=${startResp.session_id?.slice(0, 8)}`);
  }

  const sessionId = startResp.session_id;
  if (!sessionId) die("sync start failed: no session_id returned");

  const planSpinner = createSpinner("diffing against agent workspace");
  planSpinner.start();
  const plan = await apiJSON(transport, "POST", `/api/sync/plan/${sessionId}`, {
    files: manifest,
  });
  planSpinner.stop(
    true,
    `need=${(plan.need || []).length} delete=${(plan.delete || []).length}`,
  );

  const need = plan.need || [];
  const del = plan.delete || [];

    const uploadStartedAt = nowMs();
    if (need.length) {
      let uploadMode = "1 request";
      info(`upload ${need.length} changed file${need.length === 1 ? "" : "s"} as compressed bundle(s)`);
    try {
      const bundleResult = await putBundleBatched(
        transport,
        `/api/sync/bundle/${sessionId}`,
        rootDir,
        need,
      );
      // A large diff is split into several capped-size requests so no
      // single upload's transfer time depends on total diff size — a big
      // one-shot request over a slow link can otherwise sit past
      // Cloudflare's 100s edge timeout and come back as an opaque 524.
      if (bundleResult.batches > 1) uploadMode = `${bundleResult.batches} requests`;
    } catch (bundleErr) {
      const oldServer = [400, 404, 405, 415].includes(bundleErr.status);
      if (!oldServer) throw bundleErr;
      warn("server does not support gzip bundles; using compatibility upload");
      uploadMode = "compatibility mode";
      // Keep the compatibility path bounded: enough parallelism to hide WAN
      // latency without flooding relayd or exhausting file descriptors.
      const concurrency = Math.min(8, need.length);
      let cursor = 0;
      await Promise.all(Array.from({ length: concurrency }, async () => {
        while (cursor < need.length) {
          const rel = need[cursor++];
          const abs = path.join(rootDir, rel.split("/").join(path.sep));
          const uploadPath = `/api/sync/upload/${sessionId}?path=${encodeURIComponent(rel)}`;
          await putFile(transport, uploadPath, abs);
        }
      }));
    }
      ok(
        `uploaded ${need.length} file${need.length === 1 ? "" : "s"} in ${formatDuration(nowMs() - uploadStartedAt)} (${uploadMode})`,
      );
  }

  if (del.length) {
    info(`delete ${del.length} stale path${del.length === 1 ? "" : "s"}`);
    await apiJSON(transport, "POST", `/api/sync/delete/${sessionId}`, {
      paths: del,
    });
  }

  const finishSpinner = createSpinner("triggering build and rollout");
  finishSpinner.start();
  const deployPayload = {
    source: "sync",
    install_cmd: installCmd,
    build_cmd: buildCmd,
    start_cmd: startCmd,
  };
  if (args.stack) deployPayload.require_companions = true;
  if (engine) deployPayload.engine = engine;
  if (options.explicit) deployPayload.mode = mode;
  if (hostPort !== undefined) deployPayload.host_port = hostPort;
  if (servicePort !== undefined) deployPayload.service_port = servicePort;
  Object.assign(deployPayload, route);
  if (args["force-drain"] === "true") deployPayload.force_drain = true;
  if (switchMode) deployPayload.switch_mode = true;
  if (args.variant && args.variant !== "true") {
    deployPayload.variant = String(args.variant);
    if (args["variant-description"]) deployPayload.variant_description = String(args["variant-description"]);
  }
  if (args.weight !== undefined) {
    const weight = Number(args.weight);
    if (!Number.isFinite(weight) || weight < 0 || weight > 100) die("--weight must be a percent between 0 and 100");
    deployPayload.variant_weight = weight;
  }
  if (args.replicas !== undefined) {
    const replicas = parseInt(args.replicas, 10);
    if (!Number.isInteger(replicas) || replicas < 1 || replicas > 16) die("--replicas must be between 1 and 16");
    deployPayload.replicas = replicas;
  }
  const deploy = await apiJSON(
    transport,
    "POST",
    `/api/sync/finish/${sessionId}`,
    deployPayload,
  );
  finishSpinner.stop(true, `id=${deploy.id}`);

  // Persist the new workspace version so the next deploy can detect staleness.
  if (deploy.workspace_version) {
    setWorkspaceVersion(baseUrl, app, env, branch, deploy.workspace_version);
  }
  setWorkspaceLocalFingerprint(baseUrl, app, env, branch, localFingerprint);

  const noStream = (args["no-stream"] === "true" || args["no-stream"] === true) && args["stream"] !== "true" && args["stream"] !== true;
  if (!noStream) {
    info(`streaming logs (cancel the server build with relay cancel ${deploy.id})`);
    const streamStartedAt = nowMs();
    let streamedStatus = null;
    try {
      streamedStatus = await streamLogsTransport(transport, deploy.id);
    } catch (streamErr) {
      const cause = streamErr.cause?.message || streamErr.cause || "";
      warn(
        `log stream failed: ${streamErr.message}${cause ? `  (${cause})` : ""}  — falling back to polling`,
      );
    }
    let finalDeploy = await apiJSON(
      transport,
      "GET",
      `/api/deploys/${deploy.id}`,
    );
    if (!isTerminalDeployStatus(finalDeploy?.status)) {
      finalDeploy = await waitForTerminalDeployStatus(transport, deploy.id);
    }
    const appState = await apiJSON(
      transport,
      "GET",
      `/api/apps/config?app=${encodeURIComponent(app)}&env=${encodeURIComponent(env)}&branch=${encodeURIComponent(branch)}`,
    );
    const appStopped = Boolean(appState?.Stopped ?? appState?.stopped);
    const totalElapsed = formatDuration(nowMs() - totalStartedAt);
    const streamElapsed = formatDuration(nowMs() - streamStartedAt);
    const finalStatus = streamedStatus || finalDeploy?.status || "unknown";
    const duration =
      finalDeploy.started_at && finalDeploy.ended_at
        ? formatDuration(
            new Date(finalDeploy.ended_at) - new Date(finalDeploy.started_at),
          )
        : totalElapsed;
    const activeMode = appState?.mode || appState?.Mode || mode;
    const previewURL = directModes.has(activeMode) ? "" : finalDeploy.preview_url ||
      (hostPort ? `http://127.0.0.1:${hostPort}` : "");

    if (String(finalStatus).toLowerCase() === "success") {
      if (args.stack && appStopped) return false;
      if (appStopped) {
        ok(
          `deploy built in ${c.bold}${duration}${c.reset} and kept offline  ${c.dim}(stream ${streamElapsed}, total ${totalElapsed})${c.reset}`,
        );
        if (finalDeploy.image_tag)
          console.log(`  image    ${c.dim}${finalDeploy.image_tag}${c.reset}`);
        console.log(
          `  state    ${c.yellow}offline${c.reset}  ${c.dim}ready for 'relay start' when you want it live${c.reset}`,
        );
      } else {
        ok(
          `deploy ready in ${c.bold}${duration}${c.reset}  ${c.dim}(stream ${streamElapsed}, total ${totalElapsed})${c.reset}`,
        );
        if (directModes.has(activeMode) && activeMode !== "worker")
          info(activeMode + " listening on host port " + (appState?.host_port || appState?.HostPort || hostPort || servicePort || 3478));
        if (previewURL) console.log(`  ${c.cyan}${previewURL}${c.reset}`);
      }
    } else {
      const sc = statusColor(finalStatus);
      warn(
        `deploy finished with status ${sc}${finalStatus}${c.reset} after ${totalElapsed}`,
      );
      if (finalDeploy?.error) {
        err(`reason: ${finalDeploy.error}`);
      }
      if (deploy.id) {
        info(`logs: relay logs ${deploy.id}`);
      }
      process.exitCode = 1;
    }
  } else {
    info(`logs: relay logs ${deploy.id}`);
  }
  return !process.exitCode;
}

main().catch((e) => {
  const cause = e.cause?.message || e.cause;
  die(e.message + (cause ? `  (${cause})` : ""));
});
