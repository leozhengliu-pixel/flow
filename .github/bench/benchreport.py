"""Turns drive reports into small per-run tables, medians, the gate verdict and Markdown.
Runs where the benchmark runs; bench.py imports it for show and compare."""
import json, statistics, sys
from pathlib import Path

WRITE_CLASSES = {'hot-write', 'cold-write'}
GATE_WRITES = {'issue.update', 'issue.comment', 'issue.create', 'issue.delete', 'project.update', 'document.create', 'document.update', 'document.delete', 'integration.status'}
GATE_READS = {'issue.list', 'issue.detail', 'project.list', 'document.list', 'document.detail', 'sync.changes', 'search', 'initiative.list', 'label.list', 'team.list', 'user.list', 'state.list', 'issue-label.list'}
MIX_GATE = {'issue.update', 'issue.comment', 'document.update', 'project.update', 'integration.status', 'sync.changes', 'issue.detail'}

def median(values):
    values = [v for v in values if v is not None]
    if not values:
        return None
    m = statistics.median(values)
    return int(m) if float(m).is_integer() else round(m, 4)

def medians(dicts):
    """Key-wise median of flat or nested dicts; an absent counter is zero."""
    out = {}
    for k in dict.fromkeys(k for d in dicts for k in d):
        values = [d.get(k) for d in dicts]
        if any(isinstance(v, dict) for v in values):
            out[k] = medians([v or {} for v in values])
        else:
            out[k] = median([0 if k not in d else d[k] for d in dicts])
    return out

def flatten(doc):
    """One drive report (with its bench section) as a small dict."""
    ops = {}
    for name, s in doc['ops'].items():
        if name.endswith('@ttfb'):
            continue
        codes = s.get('codes') or {}
        busy = dict(s.get('busy503') or {})
        unnamed = codes.get('503', 0) - sum(busy.values())
        if unnamed > 0:
            busy['unnamed'] = unnamed
        ops[name] = dict(total=s['count'], ok=s['ok'], c4={k: v for k, v in codes.items() if k.startswith('4')}, b503=busy,
                         other5={k: v for k, v in codes.items() if k.startswith('5') and k != '503'},
                         timeouts=s.get('timeouts', 0) + codes.get('408', 0) + codes.get('504', 0), network=s.get('networkErrors', 0),
                         p50=round(s['p50Ms']), p95=round(s['p95Ms']), p99=round(s['p99Ms']),
                         write=1 if s.get('class') in WRITE_CLASSES else 0)
    g, rt = doc.get('gate') or {}, doc.get('realtime') or {}
    lag = rt.get('projectUpdate') or {}
    probes = g.get('probes') or {}
    stale = g.get('derivedStalenessP99Ms') or {}
    metrics = {
        'events received by streams': rt.get('events'),
        'project events matched': lag.get('windowMatches', 0) + lag.get('drainMatches', 0),
        'project events unobserved': lag.get('unobservedSuccesses', 0),
        'duplicate / failed-write frames': lag.get('duplicateFrames', 0) + lag.get('failedWriteFrames', 0),
        'stream breaks': rt.get('dropsOrFailures', 0),
        'probe incomplete': probes.get('incomplete'), 'probe leaked': probes.get('leaked'), 'probe torn': probes.get('torn'),
        'revocations checked': probes.get('revocations'), 'paired reads checked': probes.get('pairedReads'),
        'writeMu max hold ms': g.get('writeLockMaxHoldMs'), 'writeMu p99 hold ms': g.get('writeLockP99HoldMs'),
        'full reloads': g.get('fullReloads'), 'full reloads under writeMu': g.get('lockedFullReloads'),
        'full reloads per write': g.get('fullReloadsPerWrite'),
        'Redis workspace-lock acquisitions': g.get('workspaceLockAcquisitions'), '...by hot writers': g.get('hotWriterLockAcquisitions'),
        'workspace_lock_busy': g.get('workspaceLockBusy'),
        'staleness p99 progress ms': stale.get('projectProgress'), 'staleness p99 search ms': stale.get('search'),
    }
    metrics = {k: (None if v is None else round(v, 4)) for k, v in metrics.items()}
    if g.get('bootstrapFirstByteP95Ms') is not None:
        metrics['bootstrap first byte p95 ms'] = round(g['bootstrapFirstByteP95Ms'])
    b = doc['bench']
    n = b['run']
    invalid = []
    if b['driver'] != 'passed':
        invalid.append(f"run {n}: driver {b['driver']}")
    if b['exitedEarly']:
        invalid.append(f"run {n}: exited early {b['exitedEarly']}")
    if b['panics']:
        invalid.append(f"run {n}: {b['panics']} panics")
    if b['busyBeforePercent'] > 15:
        invalid.append(f"run {n}: machine {b['busyBeforePercent']}% busy before start")
    return dict(ops=ops, metrics=metrics, invalid=invalid, bench=b)

def verdict(ops, metrics):
    """Failed and unmeasured bounds of the single-workspace programme gate."""
    failed, unknown = [], []
    def bound(name, value, limit):
        if value is None:
            unknown.append(name)
        elif value > limit:
            failed.append(f'{name} {value}>{limit}')
    for name in sorted(MIX_GATE | (set(ops) & (GATE_WRITES | GATE_READS))):
        o = ops.get(name)
        if not o or o['ok'] < 20:
            unknown.append(name + ' (under 20 successes)')
            continue
        if name in GATE_WRITES:
            bound(name + ' p95', o['p95'], 1000)
            bound(name + ' p99', o['p99'], 2000)
        else:
            bound(name + ' p95', o['p95'], 500)
    bound('503', sum(sum(o['b503'].values()) for o in ops.values()), 0)
    bound('other 5xx', sum(sum(o['other5'].values()) for o in ops.values()), 0)
    bound('timeouts', sum(o['timeouts'] for o in ops.values()), 0)
    for key, limit in (('writeMu max hold ms', 1000), ('writeMu p99 hold ms', 250), ('full reloads under writeMu', 0), ('full reloads per write', 0.01),
                       ('...by hot writers', 0), ('workspace_lock_busy', 0), ('staleness p99 progress ms', 5000), ('staleness p99 search ms', 2000),
                       ('probe leaked', 0), ('probe torn', 0), ('probe incomplete', 0)):
        bound(key, metrics.get(key), limit)
    if 'bootstrap first byte p95 ms' in metrics:
        bound('bootstrap first byte p95 ms', metrics['bootstrap first byte p95 ms'], 1000)
    return failed, unknown

def summarize(runs):
    return medians([r['ops'] for r in runs]), medians([r['metrics'] for r in runs]), [x for r in runs for x in r['invalid']]

def codes(d):
    return ' '.join(f'{k}:{v}' for k, v in sorted(d.items()) if v) or '0'

def ordered(ops, write):
    return sorted((n for n, o in ops.items() if bool(o['write']) == write), key=lambda n: (n.startswith('probe.'), n))

def total503(run):
    return sum(sum(o['b503'].values()) for o in run['ops'].values())

def show(label, runs, tree):
    ops, metrics, invalid = summarize(runs)
    b = runs[-1]['bench']
    lines = [f"## {label}: {b['db']}, tree {tree}, " + (f'median of {len(runs)} runs' if len(runs) > 1 else '1 run')]
    for title, write in (('Writes', True), ('Reads', False)):
        lines += ['', f'| {title} | total | 2xx | 4xx | 503 by reason | other 5xx | timeouts/net | p50 | p95 | p99 |', '|---|---:|---:|---|---|---|---:|---:|---:|---:|']
        for name in ordered(ops, write):
            o = ops[name]
            lines.append(f"| {name} | {o['total']} | {o['ok']} | {codes(o['c4'])} | {codes(o['b503'])} | {codes(o['other5'])} | {o['timeouts']}/{o['network']} | {o['p50']} | {o['p95']} | {o['p99']} |")
    lines += ['', '| metric | value |', '|---|---:|']
    lines += [f"| {k} | {'n/a' if v is None else v} |" for k, v in metrics.items()]
    retries = sum(r['bench'].get('setupRetries', 0) for r in runs)
    if retries:
        lines.append(f'| runs redone after refused probe setup | {retries} |')
    if len(runs) > 1:
        lines += ['', 'Per run, 503 total / write 2xx: ' + ', '.join(f"{total503(r)}/{sum(o['ok'] for o in r['ops'].values() if o['write'])}" for r in runs)]
    failed, unknown = verdict(ops, metrics)
    lines += ['', 'Gate: ' + ('PASS' if not failed and not unknown and not invalid else 'FAIL')]
    if failed:
        lines.append('- over bound: ' + '; '.join(failed))
    if unknown:
        lines.append('- not measured: ' + '; '.join(unknown))
    if invalid:
        lines.append('- run problems: ' + '; '.join(invalid))
    return '\n'.join(lines)

def compare(a, b, runs_a, runs_b):
    (ao, am, _), (bo, bm, _) = summarize(runs_a), summarize(runs_b)
    def pair(x, y):
        if x is None or y is None:
            return f'{"n/a" if x is None else x} -> {"n/a" if y is None else y}'
        delta = round(y - x, 4)
        return f'{x} -> {y}' + (f' ({"+" if delta > 0 else ""}{delta:g})' if delta else '')
    lines = [f'## {a} -> {b} (medians)', '', '| op | total | 2xx | 4xx | 503 | other 5xx | timeouts | p50 | p95 | p99 |', '|---|---|---|---|---|---|---|---|---|---|']
    empty = dict(total=0, ok=0, c4={}, b503={}, other5={}, timeouts=0, p50=None, p95=None, p99=None, write=0)
    both = {**ao, **bo}
    for name in ordered(both, True) + ordered(both, False):
        x, y = ao.get(name, empty), bo.get(name, empty)
        cells = [pair(x['total'], y['total']), pair(x['ok'], y['ok']), pair(sum(x['c4'].values()), sum(y['c4'].values())),
                 pair(sum(x['b503'].values()), sum(y['b503'].values())), pair(sum(x['other5'].values()), sum(y['other5'].values()))] + [pair(x[k], y[k]) for k in ('timeouts', 'p50', 'p95', 'p99')]
        lines.append(f'| {name} | ' + ' | '.join(cells) + ' |')
    lines += ['', '| metric | change |', '|---|---|']
    lines += [f'| {k} | {pair(am.get(k), bm.get(k))} |' for k in dict.fromkeys([*am, *bm])]
    for label, ops, metrics in ((a, ao, am), (b, bo, bm)):
        failed, unknown = verdict(ops, metrics)
        lines += ['', f'{label}: ' + ('PASS' if not failed and not unknown else 'FAIL: ' + '; '.join(failed + unknown))]
    return '\n'.join(lines)

if __name__ == '__main__':
    # benchreport.py <folder of drive reports> <label> <tree>: writes {runs, markdown} as JSON to stdout.
    folder, label, tree = Path(sys.argv[1]), sys.argv[2], sys.argv[3]
    runs = [flatten(json.loads(p.read_text())) for p in sorted(folder.glob('*.json'))]
    print(json.dumps(dict(runs=runs, markdown=show(label, runs, tree) if runs else ''), separators=(',', ':')))
