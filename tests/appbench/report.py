#!/usr/bin/env python3
"""Turn results.jsonl into report.md and summary.csv.

  report.py RESULTS_DIR [--equivalent 3]

Each repetition ran both engines next to each other, so engines are compared
within a repetition. The interval is a 95% t interval of the log ratios. A
difference counts when the interval excludes zero and the size reaches
--equivalent percent; otherwise the two are reported as equivalent, or as
unclear when the interval is wider than the threshold allows to say.
"""
import argparse, collections, csv, json, math, os, statistics as st

T95 = {2: 12.71, 3: 4.303, 4: 3.182, 5: 2.776, 6: 2.571, 7: 2.447, 8: 2.365, 9: 2.306, 10: 2.262}


def compare(pairs, better, threshold):
    """pairs: (docker, station) per repetition. Returns difference %, low, high, verdict."""
    pairs = [(d, s) for d, s in pairs if d and s and d > 0 and s > 0]
    if len(pairs) < 2:
        return None, None, None, 'no data'
    logs = [math.log(s / d) for d, s in pairs]
    mean, half = st.mean(logs), T95.get(len(logs), 2.0) * st.stdev(logs) / math.sqrt(len(logs))
    pct = lambda x: (math.exp(x) - 1) * 100
    mid, low, high = pct(mean), pct(mean - half), pct(mean + half)
    if low <= 0 <= high or abs(mid) < threshold:
        verdict = 'equivalent' if max(abs(low), abs(high)) < 3 * threshold else 'unclear'
    else:
        verdict = 'Station' if (mid > 0) == (better == 'high') else 'Docker'
    return mid, low, high, verdict


class Report:
    def __init__(self, directory, threshold):
        self.dir, self.threshold = directory, threshold
        self.rows = [json.loads(l) for l in open(directory + '/results.jsonl', encoding='utf8')]
        self.facts = json.load(open(directory + '/facts.json', encoding='utf8'))
        self.lines, self.table, self.wins = [], [], collections.defaultdict(list)
        self.cells = collections.defaultdict(dict)
        for r in self.rows:
            if r['rep']:
                self.cells[(r['kind'], r['mode'], r['path'], r['name'], r['c'])][(r['rep'], r['engine'])] = r

    def metric(self, key, label, get, better, unit):
        cell = self.cells.get(key, {})
        reps = sorted({r for r, _ in cell})
        pairs, d, s = [], [], []
        for r in reps:
            a, b = (cell.get((r, e)) for e in ('docker', 'station'))
            try:
                a, b = a and get(a), b and get(b)
            except (KeyError, ZeroDivisionError, TypeError):
                continue
            if a is not None and b is not None:
                pairs.append((a, b)); d.append(a); s.append(b)
        if not pairs:
            return None
        mid, low, high, verdict = compare(pairs, better, self.threshold)
        spread = lambda v: st.stdev(v) / st.mean(v) * 100 if len(v) > 1 and st.mean(v) else 0
        row = dict(kind=key[0], mode=key[1], path=key[2], name=key[3], connections=key[4], metric=label, unit=unit, repetitions=len(pairs),
                   docker=st.median(d), station=st.median(s), docker_cv=spread(d), station_cv=spread(s), difference_percent=mid, low=low, high=high, verdict=verdict)
        self.table.append(row)
        return row

    def say(self, text=''):
        self.lines.append(text)

    def head(self, *names):
        self.say('| ' + ' | '.join(names) + ' |')
        self.say('|' + '---|' + '---:|' * (len(names) - 2) + '---|')

    @staticmethod
    def num(x):
        return '-' if x is None else '%.0f' % x if abs(x) >= 1000 else '%.1f' % x if abs(x) >= 100 else '%.2f' % x if abs(x) >= 1 else '%.3f' % x

    def cells_of(self, row):
        if not row:
            return ['-'] * 4
        diff = '-' if row['difference_percent'] is None else '%+.0f%% (%+.0f to %+.0f)' % (row['difference_percent'], row['low'], row['high'])
        return [self.num(row['docker']), self.num(row['station']), diff, row['verdict']]

    def write(self):
        per1k = lambda comp: (lambda r: sum(r['cpu_seconds'].get(c, 0) for c in comp) / (r['ok'] * r['cpu_wall'] / r['seconds']) * 1e6 if r['ok'] else None)
        engine = ('edge_proxy', 'engine_daemon', 'port_proxy')
        titles = {('session', 'direct'): 'Direct to the app container', ('session', 'full'): 'Full route, session mode: Caddy, edge proxy, relayd, app',
                  ('edge', 'edge'): 'Edge proxy to app, edge mode, no relayd', ('edge', 'full'): 'Full route, edge mode: Caddy, edge proxy, app'}
        say = self.say
        say('# Docker and Station running %s\n' % json.load(open(self.dir + '/app.json', encoding='utf8'))['name'] if os.path.exists(self.dir + '/app.json') else '# Docker and Station\n')
        say('Medians of %d repetitions. The difference is Station relative to Docker with a 95%% interval. "Equivalent" means below %g%% or not distinguishable.\n' % (self.facts['args']['reps'], self.threshold))
        for (mode, path), title in titles.items():
            keys = [k for k in self.cells if k[0] == 'http' and k[1:3] == (mode, path)]
            if not keys:
                continue
            say('## %s\n' % title)
            for label, get, better, unit in (
                    ('Requests/s', lambda r: r['rps'], 'high', '1/s'),
                    ('P50 latency, ms', lambda r: r['latency']['p50'], 'low', 'ms'),
                    ('P99 latency, ms', lambda r: r['latency']['p99'], 'low', 'ms'),
                    ('Server CPU per 1,000 requests, ms', per1k(('server_total',)), 'low', 'ms')):
                say('### %s\n' % label)
                self.head('Request', 'Connections', 'Docker', 'Station', 'Station vs Docker', 'Better')
                for k in keys:
                    if label == 'Requests/s' and k[3] in ('login_paced', 'profile_500rps'):
                        continue
                    say('| %s | %d | %s |' % (k[3], k[4], ' | '.join(self.cells_of(self.metric(k, label, get, better, unit)))))
                say()
            for k in keys:  # in summary.csv only
                for label, get, better, unit in (('Average latency', lambda r: r['latency']['avg'], 'low', 'ms'), ('P95 latency', lambda r: r['latency']['p95'], 'low', 'ms'),
                                                 ('Maximum latency', lambda r: r['latency']['max'], 'low', 'ms'), ('TTFB P50', lambda r: r['ttfb']['p50'], 'low', 'ms'), ('TTFB P95', lambda r: r['ttfb']['p95'], 'low', 'ms'),
                                                 ('Throughput', lambda r: r['mbps'], 'high', 'Mbit/s'), ('Engine CPU per 1,000 requests', per1k(engine), 'low', 'ms'),
                                                 ('App CPU per 1,000 requests', per1k(('app',)), 'low', 'ms'), ('relayd CPU per 1,000 requests', per1k(('relayd',)), 'low', 'ms'),
                                                 ('Server CPU used', lambda r: r['cpu_seconds']['server_total'] / r['cpu_wall'], 'low', 'cores')):
                    self.metric(k, label, get, better, unit)
        say('## WebSocket and signalling\n')
        self.head('Measurement', 'Route', 'Docker', 'Station', 'Station vs Docker', 'Better')
        for (mode, path), title in titles.items():
            for name, field, label in (('websocket', 'connect', 'WebSocket upgrade P50, ms'), ('websocket', 'message_rtt', 'Message round trip P50, ms'), ('websocket', 'message_rtt.p99', 'Message round trip P99, ms'),
                                       ('websocket', 'ping_rtt', 'Ping round trip P50, ms'), ('signalling', 'ring', 'Invite to ring P50, ms'), ('signalling', 'negotiated', 'Invite to answer and ICE P50, ms'),
                                       ('webrtc', 'negotiated', 'Invite to connected WebRTC peers P50, ms')):
                f, _, q = field.partition('.')
                row = self.metric(('scenario', mode, path, name, 0), label, lambda r: r[f][q or 'p50'], 'low', 'ms')
                if row:
                    say('| %s | %s %s | %s |' % (label, mode, path, ' | '.join(self.cells_of(row))))
        say('\n## Idle sockets\n')
        self.head('Sockets', 'Route', 'Open Docker', 'Open Station', 'Engine and relayd KB per socket, Docker', 'Station', 'Connects/s Docker', 'Station')
        for k in [k for k in self.cells if k[0] == 'hold']:
            v = {}
            for e in ('docker', 'station'):
                rs = [r for (_, x), r in self.cells[k].items() if x == e]
                v[e] = [st.median(f(r) for r in rs) for f in (lambda r: r['open'], lambda r: sum(r['added_mb'].get(c, 0) for c in (*engine, 'relayd')) * 1024 / max(1, r['open']), lambda r: r['connects_per_second'])]
            d, s = v['docker'], v['station']
            say('| %d | %s %s | %s |' % (k[4], k[1], k[2], ' | '.join(self.num(x) for x in (d[0], s[0], d[1], s[1], d[2], s[2]))))
        idle = self.cells.get(('idle', 'session', '-', 'idle', 0), {})
        if idle:
            say('\n## Idle\n')
            self.head('Component', 'Docker MB', 'Station MB', 'Docker CPU %', 'Station CPU %')
            for c in ('app', 'database', 'edge_proxy', 'engine_daemon', 'port_proxy', 'relayd', 'caddy'):
                v = [st.median(r[f].get(c, 0) for (_, e), r in idle.items() if e == x) for f in ('memory_mb', 'cpu_percent') for x in ('docker', 'station')]
                say('| %s | %s |' % (c, ' | '.join('%.2f' % x for x in v)))
        life = [k for k in self.cells if k[0] == 'lifecycle']
        if life:
            say('\n## Restart and deploy through relayd\n')
            self.head('Operation', 'Docker ms', 'Station ms', 'Station vs Docker', 'Better')
            for k in life:
                say('| %s | %s |' % (k[3], ' | '.join(self.cells_of(self.metric(k, 'Time', lambda r: r['took_ms'], 'low', 'ms')))))
            say()
            self.head('Requests failed during it, all repetitions', 'Docker', 'Station')
            for k in life:
                say('| %s | %s |' % (k[3], ' | '.join('%d of %d' % (sum(r['failed_during'] for (_, e), r in self.cells[k].items() if e == x), sum(r['failed_during'] + r['requests'] for (_, e), r in self.cells[k].items() if e == x)) for x in ('docker', 'station'))))
        say('\n## Errors\n')
        self.head('Engine', 'Requests', 'Failed', 'Scenario failures')
        for e in ('docker', 'station'):
            h = [r for r in self.rows if r['rep'] and r['engine'] == e and r['kind'] == 'http']
            say('| %s | %d | %d | %d |' % (e, sum(r['ok'] + r['failed'] for r in h), sum(r['failed'] for r in h), sum(r['failed'] for r in self.rows if r['rep'] and r['engine'] == e and r['kind'] == 'scenario')))
        cvs = [x for r in self.table if r['metric'] == 'Requests/s' for x in (r['docker_cv'], r['station_cv'])]
        if cvs:
            say('\nSpread of requests/s between repetitions (coefficient of variation): median %.1f%%, worst %.1f%%.' % (st.median(cvs), max(cvs)))
        say('\nBoth engines: ' + ', '.join('%s %s' % (k.replace('_', ' '), 'identical' if len(set(map(str, v.values()))) == 1 else 'DIFFERENT') for k, v in self.facts.items() if isinstance(v, dict) and set(v) == {'docker', 'station'}) + '.')
        open(self.dir + '/report.md', 'w', encoding='utf8', newline='\n').write('\n'.join(self.lines) + '\n')
        with open(self.dir + '/summary.csv', 'w', encoding='utf8', newline='') as f:
            w = csv.DictWriter(f, self.table[0].keys())
            w.writeheader()
            w.writerows({k: round(v, 4) if isinstance(v, float) else v for k, v in r.items()} for r in self.table)


if __name__ == '__main__':
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument('dir')
    p.add_argument('--equivalent', type=float, default=3)
    a = p.parse_args()
    Report(a.dir, a.equivalent).write()
