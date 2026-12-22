"""Compare warm CLI launch through the first correct HTTP response on Windows."""
import argparse
import http.client
import json
import re
import statistics
import subprocess
import time

def run(*cmd):
    return subprocess.check_output(cmd, text=True, timeout=30)

def check(port):
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=0.01)
    try:
        conn.connect()
        conn.sock.settimeout(0.5)
        conn.request("GET", "/")
        response = conn.getresponse()
        return response.status == 200 and response.read().strip() == b"go-basic smoke app"
    except OSError:
        return False
    finally:
        conn.close()

def agent(port, path, body):
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=20)
    try:
        conn.request("POST", path, body=json.dumps(body), headers={"Content-Type":"application/json"})
        response = conn.getresponse()
        result = response.read()
        if response.status != 200 or b"E:" in result:
            raise RuntimeError(result)
        return result
    finally:
        conn.close()


def launch(engine, port, args):
    station = ["wsl.exe", "-d", args.distro, "-u", "root", "-e", "env",
               "TMPDIR=" + args.directory, args.directory + "/station"]
    if check(port):
        raise RuntimeError("Port already serves the fixture")
    start = time.perf_counter()
    if engine == "station" and args.daemon:
        launched = agent(args.daemon, "/container/run", {"app":"bench", "net_mode":"host",
              "image":args.snapshot, "port":port})
        cleanup = None
        cid = json.loads(launched)["id"]
        print("Station daemon returned after", round((time.perf_counter()-start)*1000, 2), "ms", flush=True)
    elif engine == "station":
        output = run(*station, "run", "--app", "bench", "--net", "host",
                     "--port", str(port), "--image", args.snapshot, "/app")
        cid = re.search(r"container ([0-9a-f]+) started", output).group(1)
        cleanup = [*station, "stop", cid]
    else:
        cid = run("docker", "run", "-d", "-p", f"127.0.0.1:{port}:8080", args.image).strip()
        cleanup = ["docker", "rm", "-f", cid]
    try:
        while not check(port):
            if time.perf_counter() - start > 15:
                raise TimeoutError(engine + " did not serve the fixture")
            time.sleep(0.005)
        return round(1000 * (time.perf_counter() - start), 2)
    finally:
        if cleanup:
            run(*cleanup)
        else:
            agent(args.daemon, "/container/stop", {"app":"bench"})

def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--directory", required=True, help="WSL fixture directory")
    parser.add_argument("--image", required=True, help="local Docker fixture image")
    parser.add_argument("--distro", default="Ubuntu")
    parser.add_argument("--pairs", type=int, default=10)
    parser.add_argument("--base-port", type=int, default=37660)
    parser.add_argument("--daemon", type=int, help="Dedicated Station daemon port")
    args = parser.parse_args()
    args.snapshot = "bench"
    if args.daemon:
        args.snapshot = "fixture-" + str(time.time_ns())
        agent(args.daemon, "/build-dockerfile", {"dockerfile":args.directory+"/Dockerfile",
              "context_dir":args.directory+"/rootfs", "snapshot_name":args.snapshot})
    samples = {"station": [], "docker": []}
    for i in range(args.pairs + 1):
        order = list(samples)
        if i % 2:
            order.reverse()
        for j, engine in enumerate(order):
            ms = launch(engine, args.base_port + 2*i + j, args)
            print(i, engine, ms, flush=True)
            if i:
                samples[engine].append(ms)
    medians = {k: statistics.median(v) for k, v in samples.items()}
    print(json.dumps({"samples_ms": samples, "median_ms": medians,
                      "ratio": medians["docker"]/medians["station"]}))

if __name__ == "__main__":
    main()
