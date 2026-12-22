#!/usr/bin/env python3
"""Print benchmark, check and soak results as Markdown, and as GitHub
annotations when running in Actions."""
import glob, json, os, re, sys

out = sys.argv[1]
notes = []
for d in sorted(glob.glob(out + '/bench-*'), key=lambda d: int(re.search(r'\d+$', d).group())):
    for f in sorted(glob.glob(d + '/*.json')):
        rows = json.load(open(f)).get('summary') or []
        if not rows:
            continue
        name = '%s %s' % (os.path.basename(d), os.path.basename(f)[:-5])
        print('\n### %s\n\n| Metric | n | Median | P95 | P99 |\n|---|---:|---:|---:|---:|' % name)
        short = []
        for r in rows:
            v = [r.get(k, r.get(a)) for k, a in (('n', 'count'), ('median', 'p50'), ('p95', 'p95'), ('p99', 'p99'))]
            print('| %s %s | %s |' % (r.get('scenario', ''), r.get('metric', ''), ' | '.join('%.4g' % x if isinstance(x, (int, float)) else '-' for x in v)))
            short.append('%s=%s' % (r.get('metric') + (' (%d failed)' % r['failures'] if r.get('failures') else ''), '/'.join('%.4g' % x if isinstance(x, (int, float)) else '-' for x in v)))
        notes.append((name + ' (n/median/p95/p99)', '; '.join(short)))
for f in glob.glob(out + '/check/results.json'):
    for engine, steps in json.load(open(f)).items():
        print('\n### Checks: %s\n\n| Check | Result | Details |\n|---|---|---|' % engine)
        for k, v in steps.items():
            print('| %s | %s | %s |' % (k, 'pass' if v['ok'] else 'FAIL', json.dumps({a: b for a, b in v.items() if a != 'ok'})[:1500].replace('|', '\\|')))
        notes.append(('checks ' + engine, json.dumps(steps)))
for f in glob.glob(out + '/soak/soak-report.md'):
    text = open(f).read()
    print('\n' + text)
    notes.append(('soak', text))
if os.environ.get('GITHUB_ACTIONS'):
    # GitHub keeps ten annotations per step, of about 4 KB each.
    text = '\n'.join('[%s] %s' % n for n in notes)
    for i in range(0, min(len(text), 39000), 3900):
        part = text[i:i + 3900].replace('%', '%25').replace('\r', '').replace('\n', '%0A')
        print('::notice title=Results %02d::%s' % (i // 3900 + 1, part), file=sys.stderr)
