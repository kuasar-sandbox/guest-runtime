"""Describe the host Sentry ABI and check it against the selected Go lock."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess

MODULE = 'github.com/kuasar-sandbox/gvisor'
HELPERS = {'gvisor-sentry-prewarmer': 'runsc/prewarmer/prewarmer.c',
           'gvisor-proc-umounter': 'runsc/procumounter/procumounter.c'}


def require(condition, message):
    if not condition:
        raise SystemExit('sentry: ' + message)


def inspect(root, tag, source):
    binary = root / 'bin/gvisor-bin/gvisor_sentry'
    info = subprocess.check_output(['go', 'version', '-m', binary], text=True).splitlines()
    require(info and info[0].endswith(': go1.27.5'), 'unexpected compiler')
    rows = [line.split() for line in info[1:]]
    require(['path', MODULE + '/runsc/cmd/sentry'] in rows, 'incorrect entry point')
    for setting in ('GOOS=linux', 'GOARCH=amd64', 'GOAMD64=v1', 'CGO_ENABLED=0', '-trimpath=true'):
        require(['build', setting] in rows, 'missing ' + setting)
    require(not any(r and r[0] == '=>' for r in rows), 'module replacement')
    modules = [r[1:] for r in rows if r and r[0] == 'mod']
    deps = [r[1:] for r in rows if r and r[0] == 'dep']
    require(len(modules) == 1 and modules[0][0] == MODULE, 'incorrect main module')
    locked = (source / 'go.sum').read_text().splitlines()
    for row in modules + deps:
        require(len(row) == 3 and re.fullmatch(r'h1:[a-zA-Z0-9+/]{43}=', row[2])
                and ' '.join(row) in locked, 'unlocked Go dependency ' + ' '.join(row))
    graph = json.loads(subprocess.check_output(['go', 'mod', 'edit', '-json', source / 'go.mod'], text=True))
    require(not graph.get('Replace'), 'unexpected replacement in Sentry lock')
    pinned = {m['Path']: m['Version'] for m in graph['Require']}
    require(pinned.get(MODULE) == modules[0][1], 'incorrect gVisor version')
    if os.environ.get('REQUIRE_STABLE_SENTRY') == '1':
        require(re.fullmatch(r'v[0-9]+[.][0-9]+[.][0-9]+', modules[0][1]),
                'public Sentry releases require a stable gVisor module')
    data = binary.read_bytes()
    builds = set(re.findall(rb'kuasar-v1-[0-9a-f]{64}', data))
    require(len(builds) == 1, 'missing or ambiguous linked identity')
    digests = {'gvisor-bin/gvisor_sentry': hashlib.sha256(data).hexdigest()}
    for name in HELPERS:
        digests['gvisor-bin/' + name] = hashlib.sha256((binary.parent / name).read_bytes()).hexdigest()
    return dict(tag=tag, protocol='kuasar-launch/1', build=builds.pop().decode(), platform='linux/amd64',
                go='go1.27.5', module=modules[0], assets=digests, dependencies=deps, helpers=HELPERS)


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('root', type=Path)
    parser.add_argument('tag')
    parser.add_argument('source', type=Path)
    parser.add_argument('--build')
    args = parser.parse_args()
    record = inspect(args.root, args.tag, args.source)
    path = args.root / 'share/sentry.json'
    expected = json.dumps(record, sort_keys=True, indent=2) + '\n'
    if args.build:
        require(record['build'] == args.build, 'linked build ID differs from selected module')
        path.write_text(expected)
    else:
        require(path.is_file() and path.read_text() == expected, 'Sentry manifest differs from payload or version')


if __name__ == '__main__':
    main()
