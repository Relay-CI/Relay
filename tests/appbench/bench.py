#!/usr/bin/env python3
"""Docker next to Station, running one real application behind a real relayd.

Runs inside the container that run.sh makes. Every measurement is appended to
WORK/results.jsonl at once, and a restarted run continues after the last one.

  bench.py WORK --app apps/across.json [--reps 5] [--seconds 3] [--only REGEX]
"""
import argparse, contextlib, glob, json, os, re, shutil, signal, subprocess as sp, sys, threading, time

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
from validate import Fail, Lane, Relay, ok, request, say, sh, until

CG = '/sys/fs/cgroup/'
TICK = os.sysconf('SC_CLK_TCK')
ENGINES = ('docker', 'station')


def read(path, default=''):
    try:
        return open(path).read()
    except OSError:
        return default


def group(name, cpus):
    os.makedirs(CG + name, exist_ok=True)
    open(CG + name + '/cpuset.cpus', 'w').write(cpus)


@contextlib.contextmanager
def inside(name):
    """Processes started here inherit the CPU set, so Go sizes itself for it."""
    open(CG + name + '/cgroup.procs', 'w').write('0')
    try:
        yield
    finally:
        open(CG + 'orch/cgroup.procs', 'w').write('0')


def cgroup_of(pid):
    return read('/proc/%s/cgroup' % pid).strip().split('::')[-1].strip('/')


def cgroup_cpu(path):
    m = re.search(r'usage_usec (\d+)', read(CG + path + '/cpu.stat'))
    return int(m[1]) / 1e6 if m else 0


def pids_in(path):
    return [int(p) for f in glob.glob(CG + path + '/**/cgroup.procs', recursive=True) for p in read(f).split()]


def proc_cpu(pid):
    s = read('/proc/%d/stat' % pid)
    f = s[s.rfind(')') + 2:].split()
    return (int(f[11]) + int(f[12])) / TICK if s else 0


def pss(pids):
    total = 0
    for p in pids:
        m = re.search(r'^Pss:\s+(\d+)', read('/proc/%d/smaps_rollup' % p), re.M)
        total += int(m[1]) if m else 0
    return round(total / 1024, 2)


def docker_engine():
    """Docker's own processes: daemons and shims, and the userland port proxies."""
    out = {'engine_daemon': [], 'port_proxy': []}
    for p in pids_in('init'):
        name = read('/proc/%d/comm' % p)
        if name.startswith(('dockerd', 'containerd')):
            out['engine_daemon'].append(p)
        elif name.startswith('docker-proxy'):
            out['port_proxy'].append(p)
    return out


def docker_pid(name):
    return int(sh('docker', 'inspect', '-f', '{{.State.Pid}}', name).stdout or 0)


class Guard(threading.Thread):
    """Stops the benchmark before it can hurt anything else on the machine."""

    def __init__(self, a):
        super().__init__(daemon=True)
        self.a, self.why, self.child, self.base, self.slow = a, None, None, {}, 0
        for u in a.canary:
            self.base[u] = sorted(self.probe(u) for _ in range(10))[5]
        if self.base:
            say('canary baseline (ms)', self.base)

    def probe(self, url):
        t = time.time()
        status, _ = request(url, timeout=5)
        ok(status < 500, 'canary %s answered %s' % (url, status))
        return (time.time() - t) * 1000

    def check(self):
        free = int(re.search(r'MemAvailable:\s+(\d+)', read('/proc/meminfo'))[1]) / 1024
        ok(free > self.a.min_free_mb, 'only %d MB of memory available' % free)
        psi = re.search(r'some avg10=([\d.]+)', read('/proc/pressure/memory'))
        ok(not psi or float(psi[1]) < self.a.max_memory_pressure, 'memory pressure %s%%' % (psi and psi[1]))
        slow = False
        for u, base in self.base.items():
            slow |= self.probe(u) > max(base * self.a.canary_factor, base + 50)
        self.slow = self.slow + 1 if slow else 0
        ok(self.slow < 3, 'canary slower than %gx its baseline three times in a row' % self.a.canary_factor)

    def run(self):
        while not self.why:
            try:
                self.check()
            except Exception as e:
                self.why = str(e)
                if self.child:
                    self.child.kill()
            time.sleep(1)

    def ok(self):
        ok(not self.why, 'ABORTED by guard: %s' % self.why)


class AppLane(Lane):
    """A lane that serves the application under test instead of the test helper."""

    def setup(self, profile, source):
        self.p = profile
        self.host = '%s-%s.localhost' % (profile['name'], self.engine)
        shutil.copytree(source, self.repo, dirs_exist_ok=True)
        self.release_file(0)
        r = self.r
        r.must('POST', '/api/apps/config', self.id(engine=self.engine, mode='port', host_port=self.port, service_port=profile['service_port'],
               public_host=self.host, traffic_mode='session', resource_mode='manual', mem_limit=profile['mem_limit']))
        for k, v in profile['env'].items():
            r.must('POST', '/api/apps/secrets', self.id(key=k, value=v))

    def release_file(self, n, code=None):
        """A new asset, or with code a source change that makes the engine compile again."""
        name, text = code or ['web-client/bench-release.txt', 'release %s\n']
        open(self.repo + '/' + name, 'w').write(text % n)
        self.git('add', '-A', '-f')
        self.git('commit', '-q', '--allow-empty', '-m', 'release %s' % n)

    def refresh(self):
        """Process IDs and addresses change with every deploy."""
        slot = self.container + '__' + self.state()['active_slot']
        db = next((c['running']['container'] for c in self.r.must('GET', '/api/apps/companions' + self.query)), None)
        if self.engine == 'docker':
            self.pids = {'app': docker_pid(slot), 'database': docker_pid(db), 'edge_proxy': docker_pid(self.container)}
            self.ip = sh('docker', 'inspect', '-f', '{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}', slot).stdout.split()[0]
            self.db_ip = sh('docker', 'inspect', '-f', '{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}', db).stdout.split()[0]
        else:
            by = {c['app']: c for c in self.r.station_stats()['containers'] if c['running']}
            proxy = sh('pgrep', '-f', '__station_proxy__ %s$' % self.container).stdout.split()
            self.pids = {'app': by[slot]['pid'], 'database': by[db]['pid'], 'edge_proxy': int(proxy[0])}
            self.ip, self.db_ip = by[slot]['ip'], by[db]['ip']
        env = dict(x.split('=', 1) for x in read('/proc/%d/environ' % self.pids['app']).split('\0') if '=' in x)
        if not env.get('DB_URL'):  # the main process may be an init that hides it
            for p in pids_in(cgroup_of(self.pids['app'])):
                env.update(x.split('=', 1) for x in read('/proc/%d/environ' % p).split('\0') if '=' in x)
        self.db_url = re.sub(r'@[^:/]+', '@' + self.db_ip, env['DB_URL'])
        self.groups = {k: cgroup_of(v) for k, v in self.pids.items() if not (k == 'edge_proxy' and self.engine == 'station')}

    def sql(self, text=None, file=None):
        r = sh('psql', self.db_url, '-qAt', '-v', 'ON_ERROR_STOP=1', *(['-f', file] if file else ['-c', text]))
        ok(r.returncode == 0, 'psql: ' + r.stderr[-400:])
        return r.stdout.strip()

    def reach(self, path):
        if path == 'direct':
            return ['-base', 'http://%s:%d' % (self.ip, self.p['service_port']), '-host', self.host]
        if path == 'edge':
            return ['-base', 'http://%s:%d' % (ETH0, self.port), '-host', self.host]
        return ['-base', 'https://' + self.host, '-connect', ETH0 + ':443', '-host', self.host]

    def ready(self, timeout=60):
        want = self.p['ready_status']
        until(lambda: request('http://%s:%d%s' % (ETH0, self.port, self.p['ready']), timeout=2, headers={'Host': self.host})[0] == want, self.app + ' to answer', timeout, .005)

    # ---- resources
    def cpu(self):
        out = {k: cgroup_cpu(g) for k, g in self.groups.items()}
        if self.engine == 'station':
            out['edge_proxy'] = proc_cpu(self.pids['edge_proxy'])
            out['engine_daemon'] = proc_cpu(self.r.procs['station'].pid)
        else:
            out.update({k: sum(map(proc_cpu, v)) for k, v in docker_engine().items()})
        out['relayd'] = cgroup_cpu('relay')
        out['caddy'] = cgroup_cpu(CADDY)
        out['server_total'] = sum(out.values())
        return out

    def memory(self):
        out = {k: pss(pids_in(g)) for k, g in self.groups.items()}
        if self.engine == 'station':
            out['edge_proxy'] = pss([self.pids['edge_proxy']])
            out['engine_daemon'] = pss([self.r.procs['station'].pid])
        else:
            out.update({k: pss(v) for k, v in docker_engine().items()})
        out['relayd'] = pss(pids_in('relay'))
        out['caddy'] = pss(pids_in(CADDY))
        return out


class Bench:
    def __init__(self, a, profile):
        self.a, self.p, self.file = a, profile, a.work + '/results.jsonl'
        self.done = set()
        for l in read(self.file).splitlines():
            x = json.loads(l)
            self.done.add((x['kind'], x['name'], x['mode'], x['path'], x['c'], x['rep'], x['engine']))
        self.guard = Guard(a)

    def record(self, **x):
        with open(self.file, 'a') as f:
            f.write(json.dumps(dict(x, at=round(time.time(), 1))) + '\n')

    def loadgen(self, *args, **kw):
        self.guard.ok()
        p = sp.Popen([HERE + '/bin/loadgen', *map(str, args)], stdout=sp.PIPE, stderr=sp.PIPE, text=True, **kw)
        self.guard.child = p
        return p

    def finish(self, p):
        out, err = p.communicate(timeout=180)
        self.guard.child = None
        self.guard.ok()
        ok(p.returncode == 0, 'loadgen: ' + err[-500:])
        return json.loads(out)

    def measure(self, lane, args, warm=0):
        """One run with the CPU each component used while it ran."""
        p = self.loadgen(*args)
        if warm:
            time.sleep(warm)
        t, before = time.time(), lane.cpu()
        out = self.finish(p)
        wall, after = time.time() - t, lane.cpu()
        out['cpu_seconds'] = {k: round(after[k] - before[k], 4) for k in after}
        out['cpu_wall'] = round(wall, 3)
        return out

    def cells(self, mode):
        paths = {'session': ('direct', 'full'), 'edge': ('edge', 'full')}[mode]
        for path in paths:
            for name, s in self.p['http'].items():
                if path in s.get('paths', paths) and mode in s.get('modes', (mode,)):
                    for c in s['sweep']:
                        yield 'http', name, path, c
            for name in self.p['scenarios']:
                yield 'scenario', name, path, 0

    def run_cell(self, lane, kind, name, path, seconds):
        if kind == 'scenario':
            s = self.p['scenarios'][name]
            out = self.measure(lane, [*s['args'], *lane.reach(path), '-d', '%gs' % seconds])
        else:
            s, c = self.p['http'][name], self.c
            seconds = s.get('seconds', seconds)
            args = ['http', *lane.reach(path), '-path', s['path'], '-method', s.get('method', 'GET'), '-c', c, '-d', '%gs' % seconds, '-warm', '500ms',
                    '-expect', s.get('expect', 200), '-users', self.p['users'], '-rate', s.get('rate', 0)]
            args += ['-body', s['body']] if 'body' in s else []
            args += ['-auth'] if s.get('auth') else []
            args += ['-xff'] if s.get('xff') and path == 'direct' else []
            out = self.measure(lane, args, .5)
        if s.get('reset'):
            lane.sql(self.p['reset_sql'])
        return out

    def matrix(self, lanes, mode):
        cells = [x for x in self.cells(mode) if re.search(self.a.only, '%s/%s' % (x[2], x[1]))]
        for rep in range(0, self.a.reps + 1):  # repetition 0 warms caches and is thrown away
            began, n = time.time(), 0
            for i, (kind, name, path, c) in enumerate(cells):
                order = ENGINES if (i + rep) % 2 else ENGINES[::-1]
                for pos, e in enumerate(order):
                    key = (kind, name, mode, path, c, rep, e)
                    if key in self.done or (rep == 0 and c > 25):
                        continue
                    self.c = c
                    out = self.run_cell(lanes[e], kind, name, path, 1 if rep == 0 else self.a.seconds)
                    self.record(kind=kind, name=name, mode=mode, path=path, c=c, rep=rep, engine=e, order=pos, **out)
                    n += 1
                    time.sleep(.15)
            if n:
                say('%s mode, repetition %d: %d runs in %ds' % (mode, rep, n, time.time() - began))

    def idle(self, lanes, seconds=20):
        for rep in range(1, 4):
            if ('idle', 'idle', 'session', '-', 0, rep, 'station') in self.done:
                continue
            before = {e: l.cpu() for e, l in lanes.items()}
            time.sleep(seconds)
            for e, l in lanes.items():
                after = l.cpu()
                self.record(kind='idle', name='idle', mode='session', path='-', c=0, rep=rep, engine=e, memory_mb=l.memory(),
                            cpu_percent={k: round((after[k] - before[e][k]) / seconds * 100, 3) for k in after})

    def hold(self, lanes, mode):
        for i, (path, e) in enumerate((p, e) for p in ('direct', 'edge') for e in ENGINES):
            for rep in range(1, 4):
                if ('hold', 'idle_sockets', mode, path, int(self.p['hold'].split(',')[-1]), rep, e) in self.done:
                    continue
                l = lanes[e]
                base = l.memory()
                p = self.loadgen('hold', *l.reach(path), '-steps', self.p['hold'], stdin=sp.PIPE)
                for step in self.p['hold'].split(','):
                    line = p.stdout.readline()
                    self.guard.ok()
                    ok(line, 'hold ended: ' + (p.poll() is not None and p.stderr.read()[-300:] or ''))
                    now = l.memory()
                    self.record(kind='hold', name='idle_sockets', mode=mode, path=path, c=int(step), rep=rep, engine=e, memory_mb=now,
                                added_mb={k: round(now[k] - base[k], 2) for k in now}, **json.loads(line))
                    p.stdin.write('\n'); p.stdin.flush()
                p.communicate(timeout=60)
                self.guard.child = None
                time.sleep(1)

    def lifecycle(self, lanes, names):
        """Restart and cached redeploy through relayd, and what a visitor sees meanwhile."""
        for rep in range(1, self.a.reps + 1):
            for e in (ENGINES if rep % 2 else ENGINES[::-1]):
                l = lanes[e]
                for name in names:
                    if ('lifecycle', name, 'session', 'edge', 0, rep, e) in self.done:
                        continue
                    self.guard.ok()
                    l.drained()
                    if name.startswith('re') and name != 'restart':
                        l.release_file('%s %d %d' % (name, rep, time.time()),  # new on every run, or a cache answers
                                       self.p['code_file'] if name == 'rebuild' else None)
                    watch = self.loadgen('http', *l.reach('edge'), '-path', self.p['ready'], '-expect', self.p['ready_status'], '-c', 1, '-rate', 100, '-warm', '0s', '-d', '60s' if name == 'rebuild' else '8s')
                    time.sleep(.3)
                    t = time.time()
                    if name == 'restart':
                        l.act('restart')
                    elif name == 'stop_start':
                        l.act('stop'); t = time.time(); l.act('start')
                    else:
                        l.good()
                    l.ready()
                    took = time.time() - t
                    seen = self.finish(watch)
                    self.record(kind='lifecycle', name=name, mode='session', path='edge', c=0, rep=rep, engine=e, took_ms=round(took * 1000, 1), failed_during=seen['failed'], requests=seen['ok'], max_ms=seen['latency']['max'])
                    l.refresh()


def same(lanes, what, f):
    v = {e: f(l) for e, l in lanes.items()}
    say(what, 'identical' if len(set(map(str, v.values()))) == 1 else 'DIFFERENT', v)
    return v


def main():
    global ETH0, CADDY
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument('work')
    p.add_argument('--app', required=True)
    p.add_argument('--source', required=True, help='directory with the files the profile names')
    p.add_argument('--reps', type=int, default=5)
    p.add_argument('--seconds', type=float, default=3)
    p.add_argument('--only', default='.', help='regular expression on PATH/NAME')
    p.add_argument('--phases', default='idle,session,hold,edge,lifecycle,rebuild')
    p.add_argument('--server-cpus', default='0-3')
    p.add_argument('--load-cpus', default='4-11')
    p.add_argument('--min-free-mb', type=int, default=700)
    p.add_argument('--max-memory-pressure', type=float, default=20, help='percent, 10 s average')
    p.add_argument('--canary', action='append', default=[], help='URL of something that must stay fast; repeatable')
    p.add_argument('--canary-factor', type=float, default=1.5)
    a = p.parse_args()
    ok(os.path.exists('/bench-sandbox'), 'only run this inside the container that run.sh makes')
    profile = json.load(open(a.app))
    os.makedirs(a.work, exist_ok=True)
    signal.signal(signal.SIGTERM, lambda *_: sys.exit('stopped'))

    if 'cpuset' not in read(CG + 'cgroup.subtree_control'):
        open(CG + 'cgroup.subtree_control', 'w').write('+cpuset')
    run = read(a.work + '/run-id') or os.urandom(3).hex()
    open(a.work + '/run-id', 'w').write(run)
    os.environ['RELAY_WARM_IMAGES'] = '0'  # a one-time download at startup, not the steady state
    os.environ['RELAY_SESSION_IDLE_SECONDS'] = '20'  # default 180: only shortens the waits between deploys
    r = Relay(a.work, HERE + '/bin', 18080, 18100, run)
    for g in ('init', 'docker', 'relay', 'stationd', os.environ['STATION_CGROUP_PARENT']):
        group(g, a.server_cpus)
    group('orch', a.load_cpus)
    ETH0 = re.search(r'inet ([\d.]+)', sh('ip', '-4', 'addr', 'show', 'eth0').stdout)[1]
    try:
        with inside('stationd'):
            r.start_station()
        with inside('relay'):
            r.start_relayd()
        r.must('POST', '/api/server/config', dict(rollout_drain_seconds=5, rollout_ready_timeout_seconds=60))
        lanes = {e: AppLane(r, profile['name'] + e[0], e, r.port + i) for i, e in enumerate(ENGINES)}
        first = not os.path.exists(a.work + '/ready')
        for e, l in lanes.items():
            if first:
                l.setup(profile, a.source)
                t = time.time(); l.good()
                say('first deploy on %s, downloads included: %.1f s' % (e, time.time() - t))
            else:
                l.p, l.host = profile, '%s-%s.localhost' % (profile['name'], e)
                l.drained()
                l.act('restart')  # no calls or sessions left from an interrupted run
            l.ready(); l.refresh()
        # Caddy starts after the first deploy, and its private authority needs a moment.
        until(lambda: docker_pid('relay-global-proxy'), 'the global proxy', 90, 1)
        CADDY = cgroup_of(docker_pid('relay-global-proxy'))
        b = Bench(a, profile)
        for l in lanes.values():
            until(lambda: b.finish(b.loadgen('http', *l.reach('full'), '-path', profile['ready'], '-expect', profile['ready_status'], '-d', '200ms', '-warm', '0s'))['failed'] == 0, 'HTTPS through the global proxy', 60, 1)
        if first:
            seed = a.work + '/seed.sql'
            open(seed, 'w').write(sh(HERE + '/bin/loadgen', 'seed', '-users', str(profile['users'])).stdout)
            for l in lanes.values():
                l.sql(file=seed)
            open(a.work + '/ready', 'w').write('1')
        facts = {
            'binary': same(lanes, 'application binary', lambda l: sh('sha256sum', '/proc/%d/root%s' % (l.pids['app'], profile['binary'])).stdout.split()[0]),
            'database_version': same(lanes, 'database version', lambda l: l.sql('SHOW server_version')),
            'database_settings': same(lanes, 'database settings', lambda l: l.sql("SELECT string_agg(name||'='||setting, ',' ORDER BY name) FROM pg_settings WHERE name IN ('shared_buffers','fsync','synchronous_commit','max_connections','work_mem','wal_sync_method','jit')")),
            'rows': same(lanes, 'rows', lambda l: l.sql('SELECT (SELECT count(*) FROM accounts)||$$/$$||(SELECT count(*) FROM messages)')),
            'memory_max': same(lanes, 'app memory limit', lambda l: read(CG + l.groups['app'] + '/memory.max').strip()),
            'cpu_max': same(lanes, 'app cpu limit', lambda l: read(CG + l.groups['app'] + '/cpu.max').strip()),
            'pids_max': same(lanes, 'app pids limit', lambda l: read(CG + l.groups['app'] + '/pids.max').strip()),
            'cpus': same(lanes, 'app cpus', lambda l: re.search(r'Cpus_allowed_list:\s+(\S+)', read('/proc/%d/status' % l.pids['app']))[1]),
            'seccomp': same(lanes, 'app seccomp mode', lambda l: re.search(r'Seccomp:\s+(\d)', read('/proc/%d/status' % l.pids['app']))[1]),
            'kernel': os.uname().release, 'docker': sh('docker', 'version', '-f', '{{.Server.Version}}').stdout.strip(),
            'station': sh(HERE + '/bin/station', 'version').stdout.strip(), 'args': vars(a), 'cpu': re.search(r'model name\s+: (.*)', read('/proc/cpuinfo'))[1],
            'storage': same(lanes, 'image storage', lambda l: read('/proc/%d/mounts' % l.pids['app']).split()[0:3]),
        }
        json.dump(facts, open(a.work + '/facts.json', 'w'), indent=1)
        b.guard.start()
        phases = a.phases.split(',')
        if 'idle' in phases:
            b.idle(lanes)
        for mode in ('session', 'edge'):
            for l in lanes.values():
                l.drained()
                l.configure(traffic_mode=mode)
                l.ready(); l.refresh()
            if mode in phases:
                b.matrix(lanes, mode)
            if 'hold' in phases:
                b.hold(lanes, mode)
        for l in lanes.values():
            l.drained()
            l.configure(traffic_mode='session')
            l.ready(); l.refresh()
        if 'lifecycle' in phases:
            b.lifecycle(lanes, ('restart', 'stop_start', 'redeploy'))
        if 'rebuild' in phases:
            b.lifecycle(lanes, ('rebuild',))
        say('RESULT complete')
    finally:
        for name in list(r.procs):
            with contextlib.suppress(Exception):
                r.stop(name, signal.SIGTERM)


if __name__ == '__main__':
    try:
        main()
    except Fail as e:
        say('RESULT failed:', e)
        sys.exit(1)
