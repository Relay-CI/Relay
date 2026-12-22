#!/usr/bin/env python3
"""Disposable offline database persistence and cold restore tests for Station.
Usage: sudo python3 persistence.py /absolute/path/to/station redis postgres mysql mongo
Requires curl, nsenter, Linux cgroup v2 and access to official registry images.
Never uses the installed daemon. Do not run concurrent copies with the same cgroup.
"""
import hashlib
import json
import os
from pathlib import Path
import secrets
import shutil
import subprocess as sp
import sys
import tempfile
import time

DB = {
    "redis": ("redis:7-alpine", "/data", "redis",
              "exec redis-server --bind 127.0.0.1 --dir /data --appendonly yes",
              ["redis-cli", "--raw"], "SET relaykey 7319", "GET relaykey", "SET relaykey 9201"),
    "postgres": ("postgres:16-alpine", "/var/lib/postgresql/data", "postgres",
                 'if [ ! -s "$PGDATA/PG_VERSION" ]; then initdb -D "$PGDATA" -A trust >/dev/null; fi; exec postgres -D "$PGDATA" -k /tmp -c listen_addresses=127.0.0.1',
                 ["psql", "-h", "/tmp", "-U", "postgres", "-At", "-v", "ON_ERROR_STOP=1", "-c"],
                 "CREATE TABLE relaytest(k int); INSERT INTO relaytest VALUES (7319)", "SELECT k FROM relaytest", "UPDATE relaytest SET k=9201"),
    "mysql": ("mysql:8.4", "/var/lib/mysql", "mysql",
              'if [ ! -d /var/lib/mysql/mysql ]; then mysqld --initialize-insecure; fi; exec mysqld --skip-networking --socket=/tmp/mysql.sock --pid-file=/tmp/mysql.pid --mysqlx=OFF',
              ["mysql", "-uroot", "--socket=/tmp/mysql.sock", "-N", "-B", "-e"],
              "CREATE DATABASE relaydb; CREATE TABLE relaydb.k(n int); INSERT INTO relaydb.k VALUES (7319)", "SELECT n FROM relaydb.k", "UPDATE relaydb.k SET n=9201"),
    "mongo": ("mongo:7", "/data/db", "mongodb",
              "exec mongod --dbpath /data/db --bind_ip 127.0.0.1 --wiredTigerCacheSizeGB 0.25",
              ["mongosh", "--quiet", "--norc", "--eval"],
              "db.k.insertOne({n:7319})", "print(db.k.findOne().n)", "db.k.updateOne({},{$set:{n:9201}})")
}


def run(station, names):
    if os.geteuid() or not set(names) <= DB.keys() or not names or len(set(names)) != len(names):
        raise SystemExit(__doc__)
    if b"STATION_CGROUP_PARENT" not in station.read_bytes():
        raise SystemExit("Requires isolated cgroup parent support")
    os.umask(0o022)  # The private mkdtemp root is 0700. OCI file modes must survive extraction.
    root = Path(tempfile.mkdtemp(prefix="station-db-", dir="/var/tmp"))
    print("Private test root", root, flush=True)
    parent = "station-bench-db-" + secrets.token_hex(5)
    cg = Path("/sys/fs/cgroup") / parent
    state = root / "state"
    sock = root / "station.sock"
    env = dict(PATH="/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin",
               STATION_STATE_DIR=str(state), STATION_RUN_DIR=str(root/"run"),
               STATION_SOCKET=str(sock), STATION_TCP="0", STATION_CGROUP_PARENT=parent,
               STATION_PROXY_BIND="127.0.0.1", STATION_EGRESS="0")
    (state / "snapshots").mkdir(parents=True)
    (root / "run").mkdir()
    daemon = None
    app = None
    log = (root / "daemon.log").open("ab")

    def api(endpoint, payload=None):
        cmd = ["curl", "-q", "--fail-with-body", "--max-time", "35", "--unix-socket", str(sock)]
        cmd.extend(["-sS", "http://localhost/"+endpoint])
        if payload is not None:
            cmd.extend(["--data-binary", json.dumps(payload)])
        resp = sp.run(cmd, env=env, capture_output=True, text=True)
        if resp.returncode:
            raise RuntimeError(resp.stdout + resp.stderr)
        return json.loads(resp.stdout or "null")

    def boot():
        nonlocal daemon
        daemon = sp.Popen([station, "daemon", "--port-file="+str(root/"port")], cwd=root, env=env, stdout=log, stderr=log)
        for _ in range(150):
            if daemon.poll() is not None:
                break
            if sock.exists():
                try:
                    if api("stats")["daemon"]["pid"] == daemon.pid:
                        return
                except RuntimeError:
                    pass
            time.sleep(.05)
        raise RuntimeError("Daemon failed to start")

    def stop():
        nonlocal app
        api("container/stop", {"app": app})
        if any(c["running"] and c["app"] == app for c in (api("stats")["containers"] or [])):
            raise RuntimeError("Stop did not complete")
        app = None

    def test(name):
        nonlocal app
        image, mount, user, serve, cli, insert, select, update = DB[name]
        if shutil.disk_usage(root).free < 4 * 1024**3:
            raise RuntimeError("Insufficient disk space")
        sp.run([station, "image", "pull", image], env=env, cwd=root, check=True, timeout=300)
        snapshot = state/"snapshots"/name
        refs = [f.parent for f in (state/"oci-cache").glob("ref-*/reference")
                if f.read_text().strip() == image]
        cache = refs[0] if len(refs) == 1 else state/"oci-cache"/image.replace(":", "__")
        (cache/"rootfs").rename(snapshot)
        print(name, "manifest", hashlib.sha256((cache/"manifest.json").read_bytes()).hexdigest(), flush=True)
        volume = "db-" + name
        data = state/"volumes"/volume
        store = root / (name+"-backup")
        cid = None

        def query(sql):
            args = sql.split() if name == "redis" else [sql]
            return sp.run([station, "exec", cid, *cli, *args], cwd=root, env=env,
                          check=True, capture_output=True, text=True, timeout=15).stdout.strip()

        def start(vol, expected=None):
            nonlocal app, cid
            app = "bench-" + name
            request = dict(app=app, image=name, net_mode="none", user=user, cpus="1", memory="768m",
                           tmpfs=["/tmp:rw,size=64m,mode=1777"], pids_limit=256, stop_grace_ms=20000, volumes=[vol+":"+mount],
                           env=["PGDATA="+mount, "HOME=/tmp", "PATH=/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"],
                           command=["/bin/sh","-ec",serve])
            cid = api("container/run", request)["id"]
            deadline = time.monotonic()+150
            last_error = ""
            while True:
                try:
                    probe = {"redis":"PING", "mongo":"db.runCommand({ping:1})"}.get(name,"SELECT 1")
                    query(probe)
                    break
                except sp.CalledProcessError as exc:
                    last_error = exc.stderr[:300]
                if time.monotonic() >= deadline or not any(c["id"] == cid and c["running"] for c in api("stats")["containers"] or []):
                    for f in (state/"containers"/cid).glob("*.log"):
                        print(f.read_text()[-1300:])
                    print(last_error)
                    raise RuntimeError(name + " did not become ready or returned wrong record")
                time.sleep(.5)
            if expected is None:
                query(insert)
            if query(select) != (expected or "7319"):
                raise RuntimeError(name + " returned wrong record")

        # Create the named volume with the image account's numeric ownership.
        passwd_file = snapshot/"etc/passwd"
        if passwd_file.resolve() != passwd_file or not passwd_file.is_file():
            raise RuntimeError("Unexpected account file")
        passwd = next(line.split(":") for line in passwd_file.read_text().splitlines() if line.startswith(user+":"))
        data.mkdir(parents=True)
        os.chown(data, int(passwd[2]), int(passwd[3]))
        start(volume)
        daemon.kill()
        daemon.wait(timeout=10)
        boot()
        if api("stats")["daemon"]["supervised"] != 1 or query(select) != "7319":
            raise RuntimeError("Daemon recovery lost record")
        stop()
        sp.run(["cp","-a",data,store], check=True, env=env)
        start(volume,"7319")
        query(update)
        if query(select) != "9201":
            raise RuntimeError("Update failed")
        stop()
        sp.run(["cp","-a",store,str(data)+"-restored"], check=True, env=env)
        start(volume+"-restored","7319")
        stop()
        print(name, "PASS daemon crash, named volume restart, independent cold restore", flush=True)

    try:
        boot()
        for name in names:
            test(name)
    finally:
        try:
            if app and daemon and daemon.poll() is None:
                stop()
        finally:
            if daemon and daemon.poll() is None:
                daemon.terminate()
                daemon.wait(timeout=10)
            log.close()
            if cg.is_dir():
                for sub in cg.iterdir():
                    if sub.is_dir():
                        sub.rmdir()
                cg.rmdir()
    shutil.rmtree(root)


if __name__ == "__main__":
    if len(sys.argv)<3:
        raise SystemExit(__doc__)
    run(Path(sys.argv[1]).resolve(), sys.argv[2:])



