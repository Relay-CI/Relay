// Run only the isolated Linux package. Never benchmark an installed Relay daemon.
const fs = require("node:fs");
const path = require("node:path");
const { spawnSync } = require("node:child_process");

function options(a) {
  const env = {};
  const keys = ["_", "compare", "iterations", "density", "warm", "cold", "workload", "export", "report", "soak", "out", "resume"];
  for (const k of Object.keys(a)) if (!keys.includes(k)) throw Error("Unknown benchmark option --" + k);
  if (a._.length !== 1) throw Error("Unexpected benchmark argument");
  if (a.cold && a.warm) throw Error("Select one temperature");
  if (a.cold) throw Error("Cold image deployment is unavailable. Fresh startup uses a prepared image.");
  if (a.export && !["json","csv"].includes(a.export)) throw Error("Supported exports are json and csv");
  env.WORKLOAD = a.workload || "go";
  if (!["go","node","python"].includes(env.WORKLOAD)) throw Error("Supported HTTP workloads are go, node, python");
  const engines = (a.compare || "station").split(",");
  if (!engines.includes("station") || engines.some(e => !["station","docker","podman","runc","crun"].includes(e)))
    throw Error("Include station and optionally docker,podman,runc,crun");
  if (a.warm && (a.density || engines.length !== 1)) throw Error("Warm swaps require Station alone and exclude density");
  env.ENGINES = engines.join(",");
  env.MODE = a.warm ? "swap" : a.density ? "density" : a.soak ? "cycle" : "fresh";
  for (const [key,max] of [["density",1000],["iterations",100000]]) {
    if (a[key] && (!/^[1-9]\d*$/.test(a[key]) || Number(a[key]) > max)) throw Error("Invalid " + key);
  }
  env.ITERATIONS = env.SWAP_ITERATIONS = a.iterations || "100";
  env.DENSITY = a.density || "10";
  if (a.soak) {
    const m = /^([1-9]\d*)([smhd])$/.exec(a.soak);
    if (!m || Number(m[1]) > 604800) throw Error("Use a soak duration such as 72h");
    env.SOAK_SECONDS = String(Number(m[1]) * {s:1,m:60,h:3600,d:86400}[m[2]]);
    if (+env.SOAK_SECONDS > 604800) throw Error("Maximum soak duration is 7 days");
  } else env.SOAK_SECONDS = "0";
  if (a.resume && !(a.soak && a.out)) throw Error("Resume requires --soak and --out");
  env.RESUME = a.resume ? "1" : "0";
  return env;
}

function run(a) {
  if (a.help) return console.log("relay bench [--workload go|node|python] [--compare station,docker,podman,crun,runc] [--iterations N] [--density N | --warm] [--soak 72h] [--out DIR] [--resume] [--export json|csv] [--report]\nRequires a disposable Linux host and root. Default measures fresh processes from a prepared image. All reports are written automatically.");
  const opts = options(a);
  const script = process.env.RELAY_BENCH_SCRIPT || path.join(__dirname,"../station/bench/run-native-linux.sh");
  if (process.platform !== "linux" || process.getuid() !== 0 || !fs.existsSync(script))
    throw Error("Use a disposable Linux host as root with the benchmark source package. Set RELAY_BENCH_SCRIPT to its run-native-linux.sh.");
  const dir = path.resolve(a.out || "relay-bench-" + Date.now());
  const r = spawnSync("bash", [path.resolve(script),dir], {stdio:"inherit",env:{...process.env,...opts}});
  if (r.error) throw r.error;
  if (r.status !== 0) throw Error("Benchmark failed. Check " + dir);
}
module.exports = {run,options};

