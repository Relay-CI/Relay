const path = require("path");
const {
  loadRelayConfig,
  getServerSession,
  normalizeServerUrl,
} = require("./config");

function pick(...vals) {
  for (const v of vals) {
    if (v === undefined || v === null) continue;
    if (typeof v === "string" && v.trim() === "") continue;
    return v;
  }
  return undefined;
}

function normalizeLaneEnv(value) {
  const raw = String(value ?? "").trim().toLowerCase();
  if (!raw) return "";
  if (raw === "prod" || raw === "production") return "prod";
  if (raw === "staging" || raw === "stage") return "staging";
  if (raw === "dev" || raw === "development" || raw === "ddev") return "dev";
  if (raw === "preview") return "preview";
  return raw;
}

function loadCommandConfig(cli = {}) {
  const startDir = cli.dir && cli.dir !== true
    ? path.resolve(String(cli.dir))
    : process.cwd();
  return loadRelayConfig(startDir);
}

function serverUrl(value) {
  const raw = String(value || "").trim();
  if (!raw || raw === "true" || /[\s\\?#]/.test(raw))
    throw new Error("Enter a Relay server hostname or HTTPS URL.");
  const url = new URL(raw.includes("://") ? raw : "https://" + raw);
  if (url.protocol !== "https:" || url.username || url.password)
    throw new Error("Relay requires HTTPS without embedded credentials. Use --url https://your-server or --socket.");
  return normalizeServerUrl(url.href);
}

const directModes = new Set(["tcp", "udp", "tcp+udp", "turn", "worker"]);

function serviceOptions(args, cfg = {}, previous = {}) {
  const raw = args.protocol ?? args.mode ?? cfg?.protocol;
  const mode = String(raw ?? previous?.mode ?? "").trim().toLowerCase();
  if (raw != null && !directModes.has(mode) && !["port","traefik"].includes(mode))
    throw new Error("Choose tcp, udp, tcp+udp, turn, worker, port or traefik.");
  if (args.protocol && args.mode && args.protocol !== args.mode)
    throw new Error("Use either --protocol or --mode.");
  const direct = directModes.has(mode);
  function port(flag, key) {
    const value = args[flag] ?? (direct ? cfg?.[key] : undefined);
    if (value == null) return undefined;
    const n = Number(value);
    const min = direct && flag === "host-port" ? 1024 : 1;
    if (!Number.isInteger(n) || n < min || n > 65535)
      throw new Error("--" + flag + " must be between " + min + " and 65535.");
    return n;
  }
  const host = port("host-port", "host_port");
  const service = port("service-port", "service_port");
  if (direct) {
    if (args.hostname || args["public-host"])
      throw new Error("Direct services cannot use HTTP hostnames.");
    if (cfg?.readiness_path && !flagOn(args["switch-mode"]))
      throw new Error("Direct services cannot use readiness_path. Remove it from relay.config.json, or pass --switch-mode to ignore it.");
    if (args.variant || Number(args.replicas ?? cfg?.replicas) > 1)
      throw new Error("Direct services support one replica and no variants.");
    if (mode === "worker" && host) throw new Error("Workers do not publish a host port.");
    if (!["worker","turn"].includes(mode) && !host && !service && previous?.mode !== mode)
      throw new Error("Specify --service-port or --host-port for this service.");
  }
  return { mode, direct, host, service, explicit: raw != null };
}

function flagOn(value) {
  return value === true || value === "true";
}

// Why this deploy needs --switch-mode, or "" when it does not. Mirrors the
// server's checks so the CLI can ask before uploading anything.
function modeSwitchReason(options, previous) {
  if (!previous) return "";
  const wasDirect = directModes.has(String(previous.mode || "").toLowerCase());
  const running = !previous.stopped && Boolean(previous.active_slot);
  if (running && wasDirect !== options.direct)
    return "is running as " + (previous.mode || "an HTTP app");
  if (options.direct && (previous.public_host || previous.public_hosts?.length || previous.standby_slot))
    return "still has HTTP hostnames or a draining release";
  return "";
}

async function deploymentHost(args, interactive, ask, previousLane) {
  let raw = args.hostname ?? args["public-host"];
  const firstDeploy = !previousLane || (previousLane.has_deployed === false &&
    !previousLane.public_host && !previousLane.public_hosts?.length);
  if (raw === undefined && firstDeploy && interactive && !args["no-prompt"] && !args.yes && args.mode !== "port")
    raw = await ask("Public hostname (Enter uses the automatic route)");
  if (raw == null || raw === "") return {};
  const host = String(raw).trim().toLowerCase().replace(/^https:\/\//, "").replace(/\/$/, "");
  if (host === "true" || host.length > 253 || !host.includes(".") ||
      !host.split(".").every(label => /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/.test(label)))
    throw new Error("Enter a public hostname like app.example.com without a port or path.");
  if (args.mode === "port") throw new Error("Remove --mode port to deploy with a public hostname.");
  return { public_host: host, mode: args.mode || "traefik" };
}

function resolveConnection(cli = {}) {
  const cfg = loadCommandConfig(cli);
  const socket = pick(cli.socket, cfg.data.socket, process.env.RELAY_SOCKET);
  const url = pick(
    cli.url,
    cfg.data.url,
    process.env.RELAY_URL,
    "https://127.0.0.1:8080",
  );
  const normalizedUrl = socket ? normalizeServerUrl(url) : serverUrl(url);
  let configuredUrl = normalizeServerUrl(cfg.data.url);
  if (!socket && configuredUrl && !configuredUrl.includes("://")) configuredUrl = serverUrl(configuredUrl);
  const configuredToken = !configuredUrl || configuredUrl === normalizedUrl
    ? cfg.data.token
    : undefined;
  const savedSession = getServerSession(normalizedUrl);
  const token = pick(
    cli.token,
    configuredToken,
    savedSession && savedSession.token,
    process.env.RELAY_TOKEN,
  );
  return { cfg, socket: socket || null, url: normalizedUrl, token };
}

function resolveDeployArgs(cli = {}) {
  const { cfg, socket, url, token } = resolveConnection(cli);

  const resolved = {
    url,
    token,
    socket: socket || null,
    app:    pick(cli.app,    cfg.data.app,    process.env.RELAY_APP),
    env:    normalizeLaneEnv(pick(cli.env,    cfg.data.env,    process.env.RELAY_ENV,    "preview")),
    branch: pick(cli.branch, cfg.data.branch, process.env.RELAY_BRANCH, "main"),
    dir:    pick(cli.dir,    cfg.data.dir, "."),
  };

  const missing = [];
  if (!resolved.app) missing.push("--app (or RELAY_APP or config app)");
  // Token is not required when a socket is available — filesystem ACL is the gate.
  if (!resolved.socket && !resolved.token) missing.push("--token (or RELAY_TOKEN or config token), or --socket");
  if (!resolved.env) missing.push("--env (or RELAY_ENV or config env)");
  if (!resolved.branch) missing.push("--branch (or RELAY_BRANCH or config branch)");

  if (missing.length) {
    const used = cfg.path ? `Loaded config: ${cfg.path}` : "No config found";
    throw new Error(`${used}\nMissing required: ${missing.join(", ")}`);
  }

  return resolved;
}

function resolveServerArgs(cli = {}) {
  const { cfg, socket, url, token } = resolveConnection(cli);
  const resolved = {
    url,
    token,
    socket: socket || null,
  };
  if (!resolved.socket && !resolved.token) {
    const used = cfg.path ? `Loaded config: ${cfg.path}` : "No config found";
    throw new Error(`${used}\nMissing --token (or RELAY_TOKEN or config token), or --socket`);
  }
  return resolved;
}

/**
 * Resolve and return a transport object from CLI args / env vars / config.
 *
 *   { kind: "socket", socketPath: "...", token: "" }
 *   { kind: "http",   baseUrl: "...",    token: "..." }
 */
function resolveTransport(cli = {}) {
  const { cfg, socket, url, token } = resolveConnection(cli);
  if (socket) {
    return { kind: "socket", socketPath: socket, token: token || "" };
  }
  if (!token) {
    const used = cfg.path ? `Loaded config: ${cfg.path}` : "No config found";
    throw new Error(`${used}\nMissing --token (or RELAY_TOKEN or config token), or --socket for local auth`);
  }
  return { kind: "http", baseUrl: url, token };
}

module.exports = { serviceOptions, modeSwitchReason, flagOn, directModes, serverUrl, deploymentHost, resolveDeployArgs, resolveServerArgs, resolveTransport, normalizeLaneEnv };
