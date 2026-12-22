#!/usr/bin/env python3
"""Relay on native Linux: Docker next to Station, with a real relayd.

Everything lives in one new work directory: its own data, ports, Station state
and lane names. It needs root, cgroup v2, a local Docker daemon, git, curl and
iproute2, and the binaries from build.sh.

  validate.py check WORKDIR              functional checks and measurements
  validate.py soak  WORKDIR --hours 72   continuous exercise, resumable

Only use a disposable machine, or sandbox.sh, which gives the test its own
Docker daemon. relayd prunes images of the Docker daemon it uses.
"""
import argparse, collections, ctypes, glob, json, os, shutil, signal, socket, subprocess as sp, sys, threading, time, traceback, urllib.error, urllib.request

HERE = os.path.dirname(os.path.abspath(__file__))
T0 = time.time()
say_lock = threading.Lock()


def say(*a):
    with say_lock:
        print('%7.1f' % (time.time() - T0), *a, flush=True)


class Fail(Exception):
    pass


def ok(cond, msg):
    if not cond:
        raise Fail(msg)


def sh(*cmd, **kw):
    return sp.run(cmd, capture_output=True, text=True, **kw)


def request(url, method='GET', body=None, timeout=120, headers=None):
    data = json.dumps(body).encode() if body is not None else None
    r = urllib.request.Request(url, method=method, data=data, headers=headers or {})
    try:
        with urllib.request.urlopen(r, timeout=timeout) as x:
            return x.status, x.read().decode()
    except urllib.error.HTTPError as e:
        return e.code, e.read().decode()


def until(f, what, timeout=60, pause=.1):
    end, last = time.time() + timeout, None
    while time.time() < end:
        try:
            last = f()
            if last:
                return last
        except (OSError, ValueError, Fail) as e:
            last = repr(e)
        time.sleep(pause)
    raise Fail('timed out: %s (last: %s)' % (what, last))


def die_with_parent():
    """A killed test must not leave relayd or Station running: resuming would find two."""
    ctypes.CDLL(None).prctl(1, signal.SIGKILL)


class Relay:
    """One isolated relayd and Station daemon."""

    def __init__(self, work, binaries, api, port, run):
        self.w, self.bin, self.api_port, self.port, self.run = work, binaries, api, port, run
        self.procs, self.lanes = {}, []
        os.environ.update(STATION_STATE_DIR=work + '/station/state', STATION_RUN_DIR=work + '/station/run',
                          STATION_SOCKET=work + '/station/s.sock', STATION_TCP='0', STATION_CGROUP_PARENT='station-native-' + run)
        for d in ('repos', 'station/state', 'station/run'):
            os.makedirs(work + '/' + d, exist_ok=True)

    def start_relayd(self):
        env = dict(os.environ, RELAY_DATA_DIR=self.w + '/data', RELAY_ADDR=':%d' % self.api_port, RELAY_TOKEN='native-token',
                   RELAY_SECRET_KEY='native-disposable-key', RELAY_ACME_ADDR='127.0.0.1:%d' % (self.api_port + 1),
                   RELAY_SOCKET=self.w + '/relay.sock', RELAY_STATION_BIN=self.bin + '/station', RELAY_SEED_BASELINE_LANES='0',
                   RELAY_MAX_CONCURRENT_BUILDS='2', RELAY_BUILD_CACHE_KEEP_GB='0', RELAY_UNUSED_IMAGE_MAX_AGE_DAYS='0', GIT_TERMINAL_PROMPT='0')
        p = self.procs['relayd'] = sp.Popen([self.bin + '/relayd'], stdout=open(self.w + '/relayd.log', 'a'), stderr=sp.STDOUT, env=env, cwd=self.w, preexec_fn=die_with_parent)
        def up():
            ok(p.poll() is None, 'relayd exited')
            return self.api('GET', '/api/projects', timeout=2)[0] == 200
        until(up, 'relayd to answer', 60)

    def start_station(self):
        self.procs['station'] = sp.Popen([self.bin + '/station', 'daemon', '--port-file=' + self.w + '/station/port'],
                                         stdout=open(self.w + '/station.log', 'a'), stderr=sp.STDOUT, cwd=self.w, preexec_fn=die_with_parent)
        until(self.station_stats, 'Station to answer', 60)

    def station_stats(self):
        r = sh('curl', '-sf', '--unix-socket', os.environ['STATION_SOCKET'], 'http://s/stats')
        return json.loads(r.stdout) if r.returncode == 0 else None

    def stop(self, name, sig=signal.SIGKILL):
        p = self.procs.pop(name)
        p.send_signal(sig)
        p.wait(30)

    def api(self, method, path, body=None, timeout=120):
        return request('http://127.0.0.1:%d%s' % (self.api_port, path), method, body, timeout,
                       {'Content-Type': 'application/json', 'Authorization': 'Bearer native-token', 'X-Relay-Token': 'native-token'})

    def must(self, method, path, body=None, timeout=120):
        s, d = self.api(method, path, body, timeout)
        ok(s < 300, '%s %s: %s %s' % (method, path, s, d[:400]))
        return json.loads(d) if d[:1] in '{[' else d

    def helper(self, *args):
        return sp.Popen([self.bin + '/app', *args], stdout=sp.PIPE, stderr=sp.PIPE, text=True)

    def finish(self, p):
        out, err = p.communicate(timeout=600)
        ok(p.returncode == 0, 'helper failed: ' + err[-500:])
        return json.loads(out)


class Lane:
    def __init__(self, relay, name, engine, port, redis=False, **config):
        self.r, self.engine, self.port, self.redis = relay, engine, port, redis
        self.app = 'nat%s-%s' % (relay.run, name)
        self.repo, self.config = relay.w + '/repos/' + self.app, config
        relay.lanes.append(self)
        if not os.path.exists(self.repo):
            os.makedirs(self.repo)
            self.git('init', '-q', '-b', 'main')

    def git(self, *a):
        r = sh('git', '-c', 'user.email=native@example.invalid', '-c', 'user.name=native', '-c', 'safe.directory=*', *a, cwd=self.repo)
        ok(r.returncode == 0, 'git %s: %s' % (a, r.stderr))

    def id(self, **k):
        return dict(app=self.app, env='prod', branch='main', **k)

    @property
    def query(self):
        return '?app=%s&env=prod&branch=main' % self.app

    @property
    def container(self):
        return 'relay__%s__prod__main' % self.app

    def push(self, version, base='scratch', run='', health='/ready'):
        shutil.copy(self.r.bin + '/app', self.repo + '/app')
        with open(self.repo + '/Dockerfile', 'w') as f:
            f.write('FROM %s\n%sCOPY --chmod=755 app /srv/app\nENV VERSION=%s\nENV HEALTH=/ready\nCMD ["/srv/app"]\n' % (base, 'RUN %s\n' % run if run else '', version))
        json.dump(dict(readiness_path=health, service_port=3000), open(self.repo + '/relay.config.json', 'w'))
        json.dump(dict(services=[dict(name='cache', type='redis', version='7')] if self.redis else []), open(self.repo + '/relay.json', 'w'))
        self.git('add', '-A')
        self.git('commit', '-q', '--allow-empty', '-m', version)

    def start_deploy(self, **k):
        d = self.r.must('POST', '/api/deploys', self.id(repo_url='file://' + self.repo, source='git', engine=self.engine, mode='port', host_port=self.port, **{**self.config, **k}))
        return d.get('id') or d.get('ID') or d.get('deploy_id')

    def wait(self, deploy, timeout=420):
        def done():
            d = self.r.must('GET', '/api/deploys/' + deploy)
            d['status'] = (d.get('status') or d.get('Status') or '').lower()
            return d if d['status'] in ('success', 'failed', 'cancelled') else None
        return until(done, 'deploy ' + deploy, timeout, .1)

    def log(self, deploy):
        p = self.r.w + '/data/logs/%s.log' % deploy
        return open(p, errors='replace').read() if os.path.exists(p) else ''

    def good(self, deploy=None, **k):
        deploy = deploy or self.start_deploy(**k)
        d = self.wait(deploy)
        ok(d['status'] == 'success', 'deploy failed: %s\n%s' % (d.get('error'), self.log(deploy)[-1500:]))

    def release(self, version, **k):
        t = time.time()
        self.push(version, **k)
        self.good()
        self.serves(version)
        return time.time() - t

    def rollback(self):
        d = self.when_free(lambda: self.r.api('POST', '/api/deploys/rollback', self.id()))
        self.good(json.loads(d).get('id') or self.r.must('GET', '/api/deploys')[0]['id'])

    def when_free(self, call):
        def go():
            s, b = call()
            if s == 409 and 'running on this lane' in b or s == 409 and 'in progress' in b:
                return None
            if s == 404 and 'lane not found' in b:
                return '{}'  # never deployed
            ok(s < 300, '%s %s' % (s, b[:300]))
            return b or '{}'
        end = time.time() + 60
        while time.time() < end:
            b = go()
            if b:
                return b
            time.sleep(.1)
        raise Fail('lane stayed busy')

    def act(self, action):
        self.when_free(lambda: self.r.api('POST', '/api/apps/' + action, self.id()))

    def configure(self, **k):
        self.when_free(lambda: self.r.api('POST', '/api/apps/config', self.id(**k)))

    def state(self):
        return self.r.must('GET', '/api/apps/config' + self.query)

    def scale(self, n):
        b = json.loads(self.when_free(lambda: self.r.api('POST', '/api/apps/scale', self.id(replicas=n))))
        self.good(b['deploy_id'])

    def get(self, path, timeout=10, headers=None):
        return request('http://127.0.0.1:%d%s' % (self.port, path), timeout=timeout, headers=headers)

    def text(self, path, timeout=10):
        s, b = self.get(path, timeout)
        ok(s == 200, '%s: %s %s' % (path, s, b[:200]))
        return b

    def serves(self, version, timeout=40):
        return until(lambda: (lambda j: j if j['version'] == version else None)(json.loads(self.text('/v', 5))), '%s to serve %s' % (self.app, version), timeout)

    def drained(self):
        until(lambda: not self.state().get('standby_slot'), 'drain of ' + self.app, 90, .3)

    def load(self, seconds, clients=8, pause='2ms', path='/v'):
        return self.r.helper('load', '-url', 'http://127.0.0.1:%d%s' % (self.port, path), '-d', '%ss' % seconds, '-c', str(clients), '-pause', pause)

    def address(self):
        """Address of the app container inside its own network."""
        slot = self.container + '__' + self.state()['active_slot']
        if self.engine == 'docker':
            return sh('docker', 'inspect', '-f', '{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}', slot).stdout.split()[0]
        return next(c['ip'] for c in self.r.station_stats()['containers'] if c['app'] == slot and c['running'])

    def delete(self):
        return json.loads(self.when_free(lambda: self.r.api('POST', '/api/apps/delete-lane', self.id(confirm='DELETE')))).get('warnings')


# ---------------------------------------------------------------- measurement

ENGINE_PROCS = {'docker': ('dockerd', 'containerd', 'docker-proxy', 'nginx'), 'station': ('station',)}


def processes():
    for d in glob.glob('/proc/[0-9]*'):
        try:
            s = open(d + '/stat').read()
            name = s[s.index('(') + 1:s.rindex(')')]
            f = s[s.rindex(')') + 2:].split()
            yield int(d[6:]), name, f[0], (int(f[11]) + int(f[12])) / os.sysconf('SC_CLK_TCK')
        except (OSError, ValueError):
            pass


def usage(names):
    """CPU seconds and proportional memory of the processes named."""
    cpu = mem = 0
    for pid, name, _, secs in processes():
        if name.startswith(names):
            cpu += secs
            try:
                mem += next(int(l.split()[1]) for l in open('/proc/%d/smaps_rollup' % pid) if l.startswith('Pss:'))
            except (OSError, StopIteration):
                pass
    return cpu, mem / 1024


# -------------------------------------------------------------------- checks

class Checks:
    def __init__(self, relay, engines, only=''):
        self.only = only and set(only.split(',')) | {'deploy_and_access', 'cleanup'}
        self.r, self.engines, self.results, self.bad = relay, engines, {}, []

    def step(self, engine, name, f):
        if self.only and name not in self.only:
            return True
        t = time.time()
        try:
            out = f() or {}
            out['ok'] = True
        except Exception as e:
            out = dict(ok=False, error=str(e) if isinstance(e, Fail) else traceback.format_exc())
            self.bad.append(engine + ' ' + name)
            # Deleting a lane deletes its logs.
            shutil.copytree(self.r.w + '/data/logs', '%s/failed/%s-%s' % (self.r.w, engine, name), dirs_exist_ok=True)
        out['seconds'] = round(time.time() - t, 1)
        self.results.setdefault(engine, {})[name] = out
        say('ok  ' if out['ok'] else 'FAIL', engine, name, json.dumps({k: v for k, v in out.items() if k != 'ok'})[:900])
        json.dump(self.results, open(self.r.w + '/results.json', 'w'), indent=1)
        return out['ok']

    def run(self):
        for i, e in enumerate(self.engines):
            self.engine(e, self.r.port + 20 * i)
        if len(self.engines) == 2:
            self.step('both', 'engine_switch', self.switching)
        self.step('both', 'cleanup', self.cleanup)
        return self.bad

    def engine(self, e, port):
        r = self.r
        web, sess = Lane(r, 'web' + e[0], e, port, redis=True), Lane(r, 'sess' + e[0], e, port + 1, traffic_mode='session')
        login, listed = Lane(r, 'login' + e[0], e, port + 2), Lane(r, 'ip' + e[0], e, port + 3)
        self.web = web

        def deploy():
            times = {'first_with_redis': web.release('v1')}
            for l in (sess, login, listed):
                times[l.app.split('-')[1]] = l.release('v1')
            login.configure(access_policy='relay-login')
            listed.configure(access_policy='ip-allowlist', ip_allowlist='203.0.113.7')
            ok(login.get('/v')[0] == 401, 'login lane is open')
            ok(listed.get('/v')[0] == 403, 'allowlist lane is open')
            ok(listed.get('/v', headers={'X-Real-Ip': '203.0.113.7', 'X-Forwarded-For': '203.0.113.7'})[0] == 403, 'allowlist trusts a visitor header')
            return {'deploy_seconds': {k: round(v, 2) for k, v in times.items()}}
        if not self.step(e, 'deploy_and_access', deploy):
            return

        def steady():
            out = {}
            for name, l in (('edge', web), ('session', sess)):
                p = l.load(3, 16, '0s'); r.finish(p)  # warm
                names = ENGINE_PROCS[e] + (('relayd',) if name == 'session' else ())
                cpu, _ = usage(names)
                x = r.finish(l.load(10, 16, '0s'))
                after, mem = usage(names)
                ok(not x['failed'], str(x))
                out[name] = dict({k: round(x[k], 2) for k in ('rps', 'p50_ms', 'p95_ms', 'p99_ms')}, engine_cpu_cores=round((after - cpu) / 10, 2), engine_memory_mb=round(mem, 1))
            return out
        self.step(e, 'steady_load', steady)

        def rolling():
            web.text('/set?v=kept')
            p = web.load(45)
            t = {'deploy_seconds': round(web.release('v2'), 2)}
            web.drained()
            b = time.time(); web.rollback(); web.serves('v1'); t['rollback_seconds'] = round(time.time() - b, 2)
            x = r.finish(p)
            ok(not x['failed'], str(x))
            ok(web.text('/get') == 'kept', 'database content')
            return dict(t, requests=x['ok'], failed=0, p99_ms=x['p99_ms'])
        self.step(e, 'live_deploy_and_rollback', rolling)

        def outage(sig, seconds):
            web.drained()
            held = r.helper('hold', '-addr', '127.0.0.1:%d' % web.port, '-d', '%ds' % (seconds + 12))
            loads = {n: l.load(seconds + 10, 4) for n, l in (('edge', web), ('session', sess))}
            time.sleep(3)
            r.stop('relayd', sig)
            end, seen = time.time() + seconds, collections.Counter()
            while time.time() < end:
                seen['login %d' % login.get('/v', headers={'X-Relay-Token': 'native-token'})[0]] += 1
                seen['listed %d' % listed.get('/v')[0]] += 1
                time.sleep(.1)
            ok(set(seen) == {'login 503', 'listed 403'}, 'protected lanes while relayd was down: %s' % dict(seen))
            t = time.time(); r.start_relayd()
            until(lambda: login.get('/v', headers={'X-Relay-Token': 'native-token'})[0] == 200, 'login lane after the outage', 15)
            back = time.time() - t
            out = {n: r.finish(p) for n, p in loads.items()}
            h = r.finish(held)
            ok(not out['edge']['failed'], 'edge: %s' % out['edge'])
            # A killed relayd takes the requests it was carrying with it.
            ok(out['session']['failed'] <= (0 if sig == signal.SIGTERM else 4), 'session: %s' % out['session'])
            ok(not h['ws_broken'] and not h['streams_broken'], str(h))
            ok(login.get('/v')[0] == 401, 'login lane is open after the outage')
            return dict(down_seconds=seconds, edge_requests=out['edge']['ok'], edge_failed=0, edge_p99_ms=out['edge']['p99_ms'],
                        session_requests=out['session']['ok'], session_failed=out['session']['failed'], held_connections_broken=0, back_seconds=round(back, 2))
        self.step(e, 'relayd_killed', lambda: outage(signal.SIGKILL, 8))
        self.step(e, 'relayd_restarted', lambda: outage(signal.SIGTERM, 3))

        def proxy_crash():
            if e == 'docker':
                pid = sh('docker', 'inspect', '-f', '{{.State.Pid}}', web.container).stdout.strip()
                sh('kill', '-9', pid)
            else:
                ok(sh('pkill', '-9', '-f', '__station_proxy__ ' + web.container).returncode == 0, 'no proxy process')
            t = time.time(); web.serves('v1', 60)
            return {'recovery_seconds': round(time.time() - t, 2)}
        self.step(e, 'proxy_crash', proxy_crash)

        def proxy_removed():
            out = {}
            for l, want in ((web, 200), (login, 401), (listed, 403)):
                sh('docker', 'rm', '-f', l.container)
                t = time.time(); until(lambda: l.get('/v', 3)[0] == want, l.app + ' proxy', 60)
                out[l.app.split('-')[1]] = round(time.time() - t, 2)
            sh('docker', 'pause', web.container)
            t = time.time(); until(lambda: web.get('/v', 2)[0] == 200, 'frozen proxy', 90)
            n = sh('docker', 'ps', '-aq', '--filter', 'name=^%s$' % web.container).stdout.split()
            ok(len(n) == 1, 'proxies: %s' % n)
            return dict(recovery_seconds=out, frozen_recovery_seconds=round(time.time() - t, 2))
        if e == 'docker':
            self.step(e, 'proxy_removed', proxy_removed)

        def database():
            for i in range(20):
                ok(web.text('/push?v=%d' % i) == str(i + 1), 'write %d' % i)
            for a in ('restart', 'stop', 'start'):
                web.act(a)
            web.serves('v1')
            until(lambda: web.text('/len') == '20', 'database after restart, stop and start', 30)
            return {'writes_kept': 20}
        self.step(e, 'database_persistence', database)

        def isolation():
            seen = {}
            for name, addr in (('other_lane', sess.address() + ':3000'), ('own_container', web.address() + ':3000')):
                s, b = web.get('/dial?addr=' + addr)
                seen[name] = 'connected' if s == 200 else 'blocked'
            ok(seen == {'other_lane': 'blocked', 'own_container': 'connected'}, str(seen))
            return seen
        self.step(e, 'network_isolation', isolation)

        def limits():
            listed.configure(access_policy='public', cpu_limit='0.5', mem_limit='64m')
            listed.release('v2')
            cores = float(listed.text('/burn?ms=3000', 30))
            ok(.35 < cores < .65, 'got %s cores with a limit of 0.5' % cores)
            try:
                s = listed.get('/alloc?mb=200', 30)[0]
            except OSError:
                s = 0
            ok(s != 200, 'allocated 200 MB with a limit of 64 MB')
            listed.serves('v2', 60)
            return {'cpu_limit': .5, 'cpu_measured': cores, 'over_memory_limit': 'killed and restarted'}
        self.step(e, 'resource_limits', limits)

        def pulls():
            image = 'busybox:1.36.1-musl' if e == 'docker' else 'busybox:1.37.0-musl'
            sh('docker', 'image', 'rm', image)
            a, b = Lane(r, 'pulla' + e[0], e, port + 4), Lane(r, 'pullb' + e[0], e, port + 5)
            for l in (a, b):
                l.push('v1', base=image, run='echo pulled > /pulled')
            t = time.time()
            ids = [l.start_deploy() for l in (a, b)]
            for l, d in zip((a, b), ids):
                l.good(d); l.serves('v1')
            return {'two_first_pulls_and_deploys_seconds': round(time.time() - t, 2)}
        self.step(e, 'registry_pull', pulls)

        def building():
            # Docker's shell runs sleep itself; Station's is replaced by it.
            for p in glob.glob('/proc/[0-9]*/cmdline'):
                try:
                    cmd = open(p).read()
                    if 'echo step-started' in cmd or 'sleep\0' + '97\0' in cmd:
                        return True
                except OSError:
                    pass
            return False

        def cancel():
            sess.push('v9', base='busybox:1.36.1-musl' if e == 'docker' else 'busybox:1.37.0-musl', run='echo step-started && sleep 97')
            d = sess.start_deploy()
            until(building, 'build step', 90)
            t = time.time(); r.must('POST', '/api/deploys/cancel/' + d)
            x = sess.wait(d, 40)
            took = time.time() - t
            ok(x['status'] in ('cancelled', 'failed'), x['status'])
            sess.serves('v1')
            until(lambda: not building(), 'build step to end', 30)
            sess.release('v2')
            return {'status': x['status'], 'cancel_seconds': round(took, 2)}
        self.step(e, 'deploy_cancellation', cancel)

        def daemon():
            p = web.load(8, 4); time.sleep(1)
            r.stop('station'); time.sleep(2); r.start_station()
            x = r.finish(p)
            ok(not x['failed'], str(x))
            return {'requests': x['ok'], 'failed': 0}
        if e == 'station':
            self.step(e, 'station_daemon_killed', daemon)

    def switching(self):
        l = Lane(self.r, 'switch', 'docker', self.r.port + 60, redis=True)
        l.release('v1'); l.text('/set?v=docker')
        ok(self.r.api('POST', '/api/apps/config', l.id(engine='station'))[0] == 409, 'live switch accepted')
        for engine, before in (('station', ''), ('docker', 'docker'), ('station', 'station')):
            l.act('stop'); l.configure(engine=engine); l.engine = engine
            l.good(); l.act('start'); l.serves('v1')
            got = until(lambda: [l.get('/get')], 'database')[0]
            ok(before == '' and got[1] != 'docker' or got == (200, before), '%s, expected %r, has %s, version %s, proxies %s' %
               (engine, before, got, l.text('/v'), sh('docker', 'ps', '-a', '--format', '{{.Names}} {{.Status}} {{.Ports}}', '--filter', 'name=' + l.app).stdout))
            l.text('/set?v=' + engine)
        return {'databases': 'separate, each kept'}

    def cleanup(self):
        r, errors = self.r, []
        for l in r.lanes:
            try:
                for w in l.delete() or []:
                    if 'docker volume rm relay__' + l.app in w:
                        sh('docker', 'volume', 'rm', w.split()[-1])
            except Exception as e:  # still delete the others
                errors.append('%s: %s' % (l.app, e))
        ok(not errors, '; '.join(errors))
        name = 'nat' + r.run
        left = {k: sh('docker', *a, '--filter', 'name=' + name).stdout.split() for k, a in
                dict(containers=('ps', '-aq'), networks=('network', 'ls', '-q'), volumes=('volume', 'ls', '-q')).items()}
        if 'station' in self.engines:
            left['station'] = [c['app'] for c in r.station_stats()['containers'] or []]
        ok(not any(left.values()), 'left behind: %s' % left)


# ---------------------------------------------------------------------- soak

def snapshot(r):
    """Everything that must not grow over days."""
    s = collections.Counter()
    for pid, name, state, _ in processes():
        s['processes'] += 1
        s['zombies'] += state == 'Z'
        if name.startswith(('relayd', 'station', 'dockerd', 'nginx')):
            key = name.split(':')[0]
            try:
                s['rss_mb_' + key] += int(open('/proc/%d/statm' % pid).read().split()[1]) * 4 / 1024
                s['fds_' + key] += len(os.listdir('/proc/%d/fd' % pid))
            except OSError:
                pass
    s['net_devices'] = len(os.listdir('/sys/class/net'))
    s['netfilter_rules'] = len(sh('iptables-save').stdout.splitlines())
    s['mounts'] = len(open('/proc/mounts').readlines())
    s['docker_containers'] = len(sh('docker', 'ps', '-aq').stdout.split())
    s['docker_networks'] = len(sh('docker', 'network', 'ls', '-q').stdout.split())
    s['docker_volumes'] = len(sh('docker', 'volume', 'ls', '-q').stdout.split())
    s['docker_images'] = len(sh('docker', 'images', '-q').stdout.split())
    if 'station' in r.procs:
        s['station_containers'] = len((r.station_stats() or {}).get('containers') or [])
    s['disk_mb'] = int(sh('du', '-smx', r.w).stdout.split()[0] or 0)
    s['cgroups'] = sum(1 for _ in os.walk('/sys/fs/cgroup'))
    return {k: round(v, 1) for k, v in s.items()}


def soak(r, engines, hours):
    """Cycles until the time is used up. Progress is on disk after every step,
    so the same command continues after a crash or reboot."""
    path = r.w + '/soak-state.json'
    st = json.load(open(path)) if os.path.exists(path) else dict(elapsed=0, cycle=0, failures=[], requests=0, failed_requests=0, writes={}, version={})
    log = open(r.w + '/soak.jsonl', 'a')

    def record(kind, **k):
        log.write(json.dumps(dict(t=round(time.time()), cycle=st['cycle'], kind=kind, **k)) + '\n')
        log.flush(); os.fsync(log.fileno())

    def save():
        json.dump(st, open(path + '.tmp', 'w'), indent=1)
        os.replace(path + '.tmp', path)
    lanes = [Lane(r, 'soak' + e[0], e, r.port + i, redis=True) for i, e in enumerate(engines)]
    for l in lanes:
        if l.app not in st['version']:
            l.release('v0'); st['version'][l.app] = 'v0'; st['writes'][l.app] = 0
        else:
            # The interrupted cycle may have changed the version or written once more.
            j = until(lambda: json.loads(l.text('/v')), l.app + ' after resume', 120)
            st['version'][l.app] = j['version']
            n = int(until(lambda: l.text('/len'), 'database after resume', 120))
            if n < st['writes'][l.app]:
                st['failures'].append('resume: %s kept %d of %d writes' % (l.app, n, st['writes'][l.app]))
            st['writes'][l.app] = n
    save(); record('start', host=os.uname().release, resumed_at=st['elapsed'])

    def writes(l):
        for _ in range(20):
            st['writes'][l.app] += 1
            ok(l.text('/push?v=%d' % st['writes'][l.app]) == str(st['writes'][l.app]), 'database count')

    def intact(l):
        until(lambda: l.text('/len') == str(st['writes'][l.app]) and l.text('/last') == str(st['writes'][l.app]), '%s: %d writes in the database' % (l.app, st['writes'][l.app]), 40)

    def crash_proxy(l):
        if l.engine == 'docker':
            sh('docker', 'rm', '-f', l.container)
        else:
            sh('pkill', '-9', '-f', '__station_proxy__ ' + l.container)
        l.serves(st['version'][l.app], 90)
    while st['elapsed'] < hours * 3600:
        began = time.time(); st['cycle'] += 1
        for l in lanes:
            v = 'v%d' % st['cycle']
            def deploy():
                old = st['version'][l.app]
                l.release(v); st['version'][l.app] = v; l.drained(); intact(l)
                if st['cycle'] % 2 == 0:
                    l.rollback(); l.serves(old); st['version'][l.app] = old; l.drained()
            def scaling():
                l.scale(3); l.scale(1); l.serves(st['version'][l.app])
            def restart():
                l.act('stop'); l.act('start'); l.serves(st['version'][l.app]); intact(l)
            def kill_relayd():
                r.stop('relayd'); time.sleep(5); r.start_relayd()
            def kill_station():
                r.stop('station'); time.sleep(2); r.start_station()
            # Traffic must not notice anything in the first list.
            quiet = [('writes', lambda: writes(l)), ('deploy', deploy), ('scale', scaling), ('kill relayd', kill_relayd)]
            if l.engine == 'station':
                quiet.append(('kill station daemon', kill_station))
            for group, steps in (('live', quiet), ('disruptive', [('crash proxy', lambda: crash_proxy(l)), ('stop and start', restart)])):
                stop, results = threading.Event(), []
                def traffic():
                    while not stop.is_set():
                        results.append(r.finish(l.load(5, 4, '20ms')))
                t = threading.Thread(target=traffic) if group == 'live' else None
                if t:
                    t.start()
                for name, f in steps:
                    b = time.time()
                    try:
                        f(); record('step', lane=l.app, step=name, seconds=round(time.time() - b, 2))
                    except Exception as e:
                        msg = 'cycle %d %s %s: %s' % (st['cycle'], l.app, name, e if isinstance(e, Fail) else traceback.format_exc())
                        st['failures'].append(msg[:1500]); record('failure', lane=l.app, step=name, error=msg[:3000]); say('FAIL', msg[:600])
                        for n, start in (('relayd', r.start_relayd), ('station', r.start_station)):
                            if n not in r.procs or r.procs[n].poll() is not None:
                                start()
                    save()
                if t:
                    stop.set(); t.join()
                    n, bad = sum(x['ok'] for x in results), sum(x['failed'] for x in results)
                    st['requests'] += n; st['failed_requests'] += bad
                    record('traffic', lane=l.app, requests=n, failed=bad, p99_ms=max((x['p99_ms'] for x in results), default=0), errors=[y for x in results for y in x['errors'] or []][:5])
        record('sample', **snapshot(r))
        st['elapsed'] += time.time() - began; save(); report(r.w)
        say('cycle %d, %.1f of %.1f h, %d requests, %d failed, %d failures' % (st['cycle'], st['elapsed'] / 3600, hours, st['requests'], st['failed_requests'], len(st['failures'])))
        if len(st['failures']) > 200:
            raise Fail('too many failures')
    bad = report(r.w)
    say('RESULT', 'PASS' if not bad else 'FAIL ' + '; '.join(bad))
    return bad


def report(work):
    """Compare early with late samples and write soak-report.md."""
    st = json.load(open(work + '/soak-state.json'))
    rows = [json.loads(l) for l in open(work + '/soak.jsonl') if l.endswith('\n')]
    samples = [x for x in rows if x['kind'] == 'sample']
    bad, lines = [], []
    if st['failures']:
        bad.append('%d failed steps' % len(st['failures']))
    if st['failed_requests']:
        bad.append('%d failed requests' % st['failed_requests'])
    n = max(1, len(samples) // 5)
    # Skip the first fifth: caches and image history are still filling.
    early, late = samples[n:2 * n] or samples[:1], samples[-n:]
    for k in sorted({k for s in samples for k in s} - {'t', 'cycle', 'kind'}):
        a, b = (sorted(s.get(k, 0) for s in part)[len(part) // 2] for part in (early, late))
        grew = len(samples) >= 20 and b > a * 1.25 + (20 if k.startswith('rss') or k == 'disk_mb' else 5)
        lines.append('| %s | %s | %s | %s |' % (k, a, b, 'GROWING' if grew else 'ok'))
        if grew:
            bad.append('%s grew from %s to %s' % (k, a, b))
    with open(work + '/soak-report.md', 'w') as f:
        f.write('# Soak report\n\n%s after %.2f hours and %d cycles. %d requests, %d failed.\n\n| Metric (median) | Early | Late | |\n|---|---:|---:|---|\n%s\n\n' %
                ('PASS so far' if not bad else 'FAIL: ' + '; '.join(bad), st['elapsed'] / 3600, st['cycle'], st['requests'], st['failed_requests'], '\n'.join(lines)))
        f.write('Growth is judged from 20 cycles on.\n\n' + ''.join('- %s\n' % x.replace('\n', ' ')[:400] for x in st['failures'][-50:]))
    return bad


def main():
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument('mode', choices=['check', 'soak', 'report'])
    p.add_argument('work')
    p.add_argument('--engines', default='docker,station')
    p.add_argument('--hours', type=float, default=72)
    p.add_argument('--only', default='', help='comma separated checks; deploy_and_access always runs')
    p.add_argument('--bin', default=HERE + '/bin')
    p.add_argument('--api-port', type=int, default=18080)
    p.add_argument('--port', type=int, default=18100, help='first lane port, below the ephemeral range')
    p.add_argument('--disposable', action='store_true', help='this machine and its Docker daemon hold nothing of value')
    a = p.parse_args()
    a.work = os.path.abspath(a.work)
    if a.mode == 'report':
        return report(a.work)
    if os.geteuid() != 0 or not os.path.exists('/sys/fs/cgroup/cgroup.controllers'):
        sys.exit('needs root and cgroup v2')
    if not a.disposable:
        sys.exit('This test prunes and fills the Docker daemon it uses. Run sandbox.sh, or add --disposable on a throwaway machine.')
    others = [n for n in sh('docker', 'ps', '-a', '--format', '{{.Names}}').stdout.split() if n == 'relay-global-proxy' or n.startswith('relay__') and not n.startswith('relay__nat')]
    if others or sh('pgrep', '-x', 'relayd').returncode == 0:
        sys.exit('Another Relay installation uses this machine or Docker daemon (%s). Use sandbox.sh.' % (others[:3] or 'relayd is running'))
    resumed = os.path.exists(a.work + '/run-id')
    if not resumed:
        for port in range(a.port, a.port + 80):
            with socket.socket() as s:
                if s.connect_ex(('127.0.0.1', port)) == 0:
                    sys.exit('port %d is in use, perhaps by an earlier run; choose another --port' % port)
    if resumed and a.mode == 'check':
        sys.exit('check needs a new work directory')
    os.makedirs(a.work, mode=0o700, exist_ok=True)
    if not resumed:
        open(a.work + '/run-id', 'w').write(os.urandom(3).hex())
    engines = a.engines.split(',')
    r = Relay(a.work, os.path.abspath(a.bin), a.api_port, a.port, open(a.work + '/run-id').read())
    signal.signal(signal.SIGTERM, lambda *_: sys.exit('stopped'))
    try:
        if 'station' in engines:
            r.start_station()
        r.start_relayd()
        r.must('POST', '/api/server/config', dict(rollout_drain_seconds=5, rollout_ready_timeout_seconds=30))
        if a.mode == 'soak':
            return 3 if soak(r, engines, a.hours) else 0
        c = Checks(r, engines, a.only)
        bad = c.run()
        say('RESULT', 'PASS' if not bad else 'FAIL ' + ', '.join(bad))
        return bad
    finally:
        for name in list(r.procs):
            try:
                r.stop(name, signal.SIGTERM)
            except Exception as e:
                say('stop', name, e)


if __name__ == '__main__':
    result = main()
    sys.exit(result if isinstance(result, int) else 1 if result else 0)
