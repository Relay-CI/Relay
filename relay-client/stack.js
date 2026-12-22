"use strict";

const fs = require("node:fs");
const path = require("node:path");
const { serviceOptions } = require("./deploy");

function planStack(file) {
  const root = path.dirname(fs.realpathSync(file));
  const { project, services } = JSON.parse(fs.readFileSync(file, "utf8"));
  const valid = name => typeof name === "string" && /^[a-z0-9][a-z0-9-]*$/.test(name);
  if (!valid(project) || !services || Array.isArray(services) || !Object.keys(services).length)
    throw Error("Expected a project and a non-empty services object");
  const planned = new Map();
  const pending = new Set();
  function visit(name) {
    if (planned.has(name)) return;
    if (!valid(name) || !Object.hasOwn(services, name))
      throw Error("Unknown or invalid service: " + name);
    if (pending.has(name)) throw Error("Dependency cycle at " + name);
    pending.add(name);
    const svc = services[name];
    const keys = ["root","depends_on","hostname","engine","protocol","host_port","service_port","replicas"];
    if (!svc || typeof svc.root !== "string" || !svc.root || Object.keys(svc).some(k => !keys.includes(k)))
      throw Error(name + ": specify root and supported service settings only");
    const dir = fs.realpathSync(path.resolve(root, svc.root));
    const rel = path.relative(root, dir);
    if (path.isAbsolute(rel) || rel.split(path.sep)[0] === ".." || !fs.statSync(dir).isDirectory())
      throw Error(name + ": root must be inside the stack");
    if (!Array.isArray(svc.depends_on ?? [])) throw Error(name + ": depends_on must be an array");
    for (const dep of svc.depends_on ?? []) visit(dep);
    const read = f => fs.existsSync(path.join(dir,f)) ? JSON.parse(fs.readFileSync(path.join(dir,f),"utf8")) : {};
    const cfg = read("relay.config.json");
    const engine = svc.engine ?? read(".relay.json").engine ?? cfg.engine;
    if (engine && !["station","docker"].includes(engine)) throw Error(name + ": invalid engine");
    const flags = { engine, protocol:svc.protocol, hostname:svc.hostname, replicas:svc.replicas,
      "host-port":svc.host_port, "service-port":svc.service_port };
    const options = serviceOptions(flags,cfg);
    if (svc.replicas !== undefined && (!Number.isInteger(svc.replicas) || svc.replicas < 1 || svc.replicas > 16))
      throw Error(name + ": invalid replica count");
    const companions = read("relay.json").services ?? [];
    if (!Array.isArray(companions) || companions.some(c => !valid(c?.name) || typeof c.type !== "string" || !c.type)) throw Error(name + ": invalid relay.json services");
    if (engine === "station" && (options.direct || companions.length || (svc.replicas ?? cfg.replicas) > 1))
      throw Error(name + ": use Docker for direct services, companions or replicas");
    pending.delete(name);
    planned.set(name,{ app:project+"-"+name, dir, flags, companions, engineOverride:svc.engine });
  }
  for (const name of Object.keys(services)) visit(name);
  return [...planned.values()];
}

async function deployStack(plan, deploy) {
  for (const service of plan) {
    if (!await deploy(service)) throw Error("Stack halted at " + service.app + ". Check deployment logs and lane status.");
  }
}
module.exports = { planStack, deployStack };
