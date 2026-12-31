#!/usr/bin/env python3
"""Check the packaged host executables and rejection paths on Linux/amd64."""
import json
import os
import re
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile

ROOT = Path(__file__).resolve().parents[1]


def validate(bundle, tag, expected_error=None, publish=False):
    result = subprocess.run(['bash', ROOT / 'scripts/release.sh', 'validate', 'sentry', tag, 'x86_64', bundle],
                            capture_output=True, text=True, timeout=120,
                            env=dict(os.environ, REQUIRE_STABLE_SENTRY='1' if publish else '0'))
    if expected_error is None:
        if result.returncode:
            raise SystemExit(result.stderr)
    elif not result.returncode or expected_error not in result.stderr:
        raise SystemExit(f'expected rejection for {expected_error!r}, got {result.returncode}: {result.stderr}')


def exercise(original):
    archive, = (original / 'assets').iterdir()
    tag = 'sentry-' + archive.name.removeprefix('gvisor-sentry-x86_64-').removesuffix('.tar.gz')
    validate(original, tag)
    with tempfile.TemporaryDirectory() as directory:
        scratch = Path(directory)
        tree = scratch / 'tree'
        tree.mkdir()
        tree.chmod(0o755)
        bundle = scratch / 'bundle'
        (bundle / 'assets').mkdir(parents=True)
        shutil.copyfile(original / 'release-notes.md', bundle / 'release-notes.md')
        subprocess.run(['tar', '-xpzf', archive, '-C', tree], check=True)

        def reject(message):
            subprocess.run(['tar', '--owner=0', '--group=0', '--numeric-owner', '-czf',
                            bundle / 'assets' / archive.name, '-C', tree, '.'], check=True)
            validate(bundle, tag, message)

        manifest = tree / 'share/sentry.json'
        raw = manifest.read_bytes()
        record = json.loads(raw)
        stable = re.fullmatch(r'v[0-9]+[.][0-9]+[.][0-9]+', record['module'][1])
        validate(original, tag, None if stable else 'require a stable gVisor module', publish=True)
        record['module'][1] = 'v0.0.0-wrong'
        manifest.write_text(json.dumps(record, sort_keys=True, indent=2) + '\n')
        reject('manifest differs')
        manifest.write_bytes(raw)
        helpers = tree / 'bin/gvisor-bin'
        warmer = helpers / 'gvisor-sentry-prewarmer'
        original_bytes = warmer.read_bytes()
        warmer.write_bytes(original_bytes + b'changed')
        reject('manifest differs')
        warmer.unlink()
        reject('missing Sentry executable')
        warmer.write_bytes(original_bytes)
        warmer.chmod(0o755)
        (helpers / 'runsc').write_text('unexpected')
        reject('outside the exact sentry release layout')
        (helpers / 'runsc').unlink()
        shutil.rmtree(tree / 'share/licenses/sentry/gvisor')
        reject('license material is missing or empty: gvisor')
    print('Sentry archive and five rejection cases passed')


if __name__ == '__main__':
    exercise(Path(sys.argv[1]).resolve())
