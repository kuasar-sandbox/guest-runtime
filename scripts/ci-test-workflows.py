#!/usr/bin/env python3
"""Release/PR workflow and Runtime ABI contracts.

Accept a platform checkout argument or KUASAR_PLATFORM_ROOT; otherwise provision
the platform test dependency from main once. Supplied checkouts run offline.
"""
import contextlib
import importlib.util
import hashlib
import os
from pathlib import Path
import re
import shlex
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

import yaml

ROOT = Path(__file__).resolve().parents[1]
sys.dont_write_bytecode = True



@contextlib.contextmanager
def platform_fixture(explicit=None):
    """Use a declared checkout, or freeze the test framework's normal main ref.

    Platform mechanism changes land before their component callers. This is a
    workflow-test dependency, not a released component or test-source selector.
    """
    if explicit:
        platform = Path(explicit).resolve()
        if not (platform / "release/producer-inputs.py").is_file():
            raise ValueError("platform test dependency lacks release/producer-inputs.py: " + str(platform))
        yield platform
        return
    with tempfile.TemporaryDirectory(prefix="workflow-platform-") as directory:
        platform = Path(directory)
        environment = dict(os.environ, GIT_TERMINAL_PROMPT="0", GCM_INTERACTIVE="never")
        def git(*args):
            return subprocess.check_output(["git", "-C", str(platform), *args],
                env=environment, text=True, timeout=120).strip()
        repository = "https://github.com/kuasar-sandbox/kuasar-sandbox.git"
        ref = "refs/heads/main"
        observed = git("ls-remote", "--exit-code", "--refs", repository, ref).split()
        if len(observed) != 2 or observed[1] != ref or not re.fullmatch(r"[0-9a-f]{40}", observed[0]):
            raise ValueError("invalid platform test dependency identity")
        git("init", "--quiet", "--template=")
        git("config", "core.hooksPath", "/dev/null")
        git("remote", "add", "origin", repository)
        git("fetch", "--quiet", "--no-tags", "--depth=1", "origin", ref)
        if git("rev-parse", "FETCH_HEAD") != observed[0]:
            raise ValueError("platform test dependency moved during admission")
        git("checkout", "--quiet", "--detach", "FETCH_HEAD")
        if not (platform / "release/producer-inputs.py").is_file():
            raise ValueError("platform main must provide release/producer-inputs.py before component workflow tests")
        print("workflow test platform:", observed[0], git("rev-parse", "HEAD^{tree}"), flush=True)
        yield platform



def check_platform_fixture_failures():
    """Provisioning must fail closed before any workflow contract is executed."""
    case = unittest.TestCase()
    with tempfile.TemporaryDirectory() as directory:
        with patch.object(subprocess, "check_output", side_effect=AssertionError("unexpected network")):
            with case.assertRaisesRegex(ValueError, "lacks release/producer-inputs.py"):
                with platform_fixture(directory):
                    case.fail("accepted a missing explicit dependency")
    ref = "refs/heads/main"
    for failure in ("bad-ref", "bad-sha", "moved", "fetch-failure", "timeout"):
        def git(command, **kwargs):
            case.assertEqual(kwargs["timeout"], 120)
            case.assertEqual(kwargs["env"]["GIT_TERMINAL_PROMPT"], "0")
            case.assertEqual(kwargs["env"]["GCM_INTERACTIVE"], "never")
            args = command[3:]
            if args[0] == "ls-remote":
                return (("invalid" if failure == "bad-sha" else "a" * 40) + "\t" +
                        ("refs/heads/other" if failure == "bad-ref" else ref) + "\n")
            if args[0] == "fetch":
                case.assertEqual(args, ["fetch", "--quiet", "--no-tags", "--depth=1", "origin", ref])
                if failure == "timeout":
                    raise subprocess.TimeoutExpired(command, 120)
                if failure == "fetch-failure":
                    raise subprocess.CalledProcessError(1, command)
            if args[0] == "rev-parse":
                return "b" * 40  # Ref changed after the first observation.
            return ""
        expected = (subprocess.TimeoutExpired if failure == "timeout" else
                    subprocess.CalledProcessError if failure == "fetch-failure" else ValueError)
        with patch.object(subprocess, "check_output", side_effect=git) as calls:
            with case.assertRaises(expected):
                with platform_fixture():
                    case.fail("accepted " + failure)
            commands = [call.args[0][3:] for call in calls.call_args_list]
            case.assertEqual(sum(c[0] == "ls-remote" for c in commands), 1)
            case.assertFalse(any(c[0] == "checkout" for c in commands))
            case.assertLessEqual(sum(c[0] == "fetch" for c in commands), 1)
    print("platform fixture: missing helper, invalid identity, movement and transport failures rejected")


def check(platform):
    workflows = {}
    for filename in ("release-runtime.yml", "release-vmlinux.yml", "delete-preview.yml"):
        text = (ROOT / ".github/workflows" / filename).read_text()
        jobs = yaml.safe_load(text)["jobs"]
        workflows[filename] = jobs
        for name, job in jobs.items():
            assert job["runs-on"] == ("${{ matrix.runner }}" if name == "build" else "ubuntu-latest"), (filename, name)
            assert "github.event.repository.visibility == 'public'" in job["if"]
            assert "github.event.repository.full_name == github.repository" in job["if"]
            assert job["permissions"].get("contents", "read") == ("write" if name in ("publish", "delete") else "read")
            for step in job["steps"]:
                assert "create-github-app-token" not in step.get("uses", "")
                assert "actions/cache@" not in step.get("uses", "")
                if "actions/checkout@" in step.get("uses", ""):
                    assert step["with"]["persist-credentials"] is False
                if "actions/upload-artifact@" in step.get("uses", ""):
                    if name == "preflight":
                        assert step["name"] == "Upload Workbench selection"
                        assert step["with"]["path"].splitlines() == ["workbench.json", "producer-inputs.tar", "preview-evidence.json"]
                        assert step["with"]["name"] == filename.removeprefix("release-").removesuffix(".yml") + "-workbench-${{ github.run_id }}"
                    else:
                        assert step["with"]["path"] == "src/guest-runtime/release-bundle"
                        assert "matrix.arch" in step["with"]["name"]
                    assert step["with"]["retention-days"] == 1
                if "run" in step:
                    subprocess.run(["bash", "-n"], input=step["run"], text=True, check=True)
                if step.get("uses") == "./trusted/platform/.github/actions/workbench":
                    assert "GH_TOKEN" not in step.get("env", {})
                    assert "GITHUB_TOKEN" not in step.get("env", {})
                    assert step["with"]["selection"] == "workbench-selection/workbench.json"
                    assert step["with"]["cpus"] == '2' and step["with"]["memory-gib"] == '8'
                    subprocess.run(["bash", "-n"], input=step["with"]["run"], text=True, check=True)
                    if name == "build":
                        assert step["with"]["sources"] == "src"
                        assert step["with"]["arch"] == "${{ matrix.arch }}"
        for forbidden in ("self-hosted", "/var/cache/kuasar", "/var/lib/kuasar-ci", "goproxy.cn", "tsinghua.edu.cn", "GOTOOLCHAIN: local"):
            assert forbidden not in text, (filename, forbidden)
        if "build" in jobs:
            assert jobs["build"]["strategy"] == {"fail-fast": False, "matrix": {"include": [
                {"arch": "x86_64", "runner": "ubuntu-24.04"},
                {"arch": "aarch64", "runner": "ubuntu-24.04-arm"},
            ]}}
            assert jobs["build"]["env"]["TARGET_ARCH"] == "${{ matrix.arch }}"
            assert jobs["publish"]["needs"] == ["preflight", "build"]
            selection = [s for s in jobs['preflight']['steps'] if 'workbench.py select' in s.get('run', '')]
            assert len(selection) == 1
            assert selection[0]['env'] == {'GH_TOKEN': '${{ github.token }}'}
            assert '--framework-sha "${{ steps.framework.outputs.sha }}" --output workbench.json' in selection[0]['run']
            assert text.count('workbench.py select') == 1
            assert 'artifact-build' not in text and 'artifact-cross' not in text
            for stage in ("build", "publish"):
                steps = {s["name"]: s for s in jobs[stage]["steps"]}
                assert steps["Check out trusted platform tooling"]["with"]["ref"] == "${{ needs.preflight.outputs.framework_sha }}"
            publish = {s["name"]: s for s in jobs["publish"]["steps"]}
            assert "publish-release.sh assemble" in publish["Assemble the two validated architecture archives"]["run"]
            for arch in ("x86_64", "aarch64"):
                assert f"Download validated {arch} bundle" in publish
    sentry = yaml.safe_load((ROOT / ".github/workflows/release-sentry.yml").read_text())
    assert sentry['on']['workflow_dispatch']['inputs']['publish']['default'] is False
    assert sentry['permissions'] == {'contents': 'read'}
    assert sentry['env']['GOWORK'] == 'off'
    assert sentry['jobs']['publish']['needs'] == 'build'
    assert sentry['jobs']['publish']['permissions'] == {'contents': 'write'}
    assert 'inputs.publish' in sentry['jobs']['publish']['if']
    build, publish = sentry['jobs']['build'], sentry['jobs']['publish']
    bundle, = (s for s in build['steps'] if s.get('id') == 'bundle')
    upload, = (s for s in build['steps'] if 'actions/upload-artifact@' in s.get('uses', ''))
    download, = (s for s in publish['steps'] if 'actions/download-artifact@' in s.get('uses', ''))
    assert build['steps'].index(bundle) < build['steps'].index(upload)
    assert build['outputs']['artifact_name'] == upload['with']['name'] == '${{ steps.bundle.outputs.name }}'
    assert download['with']['name'] == '${{ needs.build.outputs.artifact_name }}'
    with tempfile.TemporaryDirectory() as tmp:
        output = Path(tmp) / 'output'
        for attempt in ('1', '2'):
            env = dict(os.environ, GITHUB_OUTPUT=str(output), GITHUB_RUN_ID='123', GITHUB_RUN_ATTEMPT=attempt)
            subprocess.run(['bash', '-eo', 'pipefail', '-c', bundle['run']], env=env, check=True)
        assert output.read_text().splitlines() == ['name=sentry-123-1', 'name=sentry-123-2']
    print("Sentry publish: reuse the successful build's artifact on publish-only retries PASS")
    for name, job in sentry['jobs'].items():
        assert "github.ref == 'refs/heads/main'" in job['if']
        assert job['runs-on'] == 'ubuntu-24.04'
        for step in job['steps']:
            if 'actions/checkout@' in step.get('uses', ''):
                assert step['with']['persist-credentials'] is False
            if 'run' in step:
                subprocess.run(["bash", "-n"], input=step["run"], text=True, check=True)
            if name == 'build':
                assert not step.get('env')
    pr = yaml.safe_load((ROOT / ".github/workflows/integration-tests.yml").read_text())
    assert pr["jobs"]["ci"]["uses"] == "kuasar-sandbox/kuasar-sandbox/.github/workflows/ci-entry.yml@main"
    check_preview_cleanup(workflows['delete-preview.yml']['delete'])
    for filename in ("release-runtime.yml", "release-vmlinux.yml"):
        validation = next(step for step in workflows[filename]["preflight"]["steps"]
                          if step.get("name") == "Validate hosted workflow contracts")
        assert validation["run"] == "python3 scripts/ci-test-workflows.py trusted/platform"
    runtime = {s["name"]: s for s in workflows["release-runtime.yml"]["build"]["steps"]}
    names = list(runtime)
    assert names.index("Download Workbench selection") < names.index("Restore fixed producer inputs")
    assert runtime["Check out trusted build checks"]["with"]["ref"] == "${{ github.workflow_sha }}"
    preflight = {row['name']: row for row in workflows['release-runtime.yml']['preflight']['steps']}
    admitted = preflight['Freeze admitted source and selected dependency tags']
    for name in ('accelerator', 'sandboxer'):
        assert '--dependency ' + name + ' "$' + name.upper() + '_TAG" "$' + name.upper() + '_SHA"' in admitted['run']
    assert 'producer-inputs.py restore workbench-selection/producer-inputs.tar runtime "$SOURCE_SHA" src' in runtime['Restore fixed producer inputs']['run']
    freeze = runtime["Freeze clean source cache trust before installing verified assets"]
    assert freeze["env"] == {"GH_TOKEN": "${{ github.token }}"}
    assert names.index("Restore fixed producer inputs") < names.index(freeze["name"])
    assert names.index(freeze["name"]) < names.index("Build test and package runtime image")
    check_runtime_cache_scope(freeze["run"])
    for name in ("Download the selected sandboxer release assets", "Verify and install the selected sandbox-init"):
        assert runtime[name]["if"] == "needs.preflight.outputs.sandboxer_version != ''"
    for stage in ("build", "publish"):
        old = next(row for row in workflows["release-runtime.yml"][stage]["steps"]
                   if row["name"] == "Check out trusted historical Runtime packaging")
        assert old["if"] == "needs.preflight.outputs.sandboxer_version != ''"
        assert old["with"]["ref"] == "998e5ed5573ab71fe9ed81ccddd562dc590eb0a3"
    assert names.index(freeze["name"]) < names.index("Verify and install the selected sandbox-init")
    assert "--source-sha" in runtime["Verify and install the selected sandbox-init"]["run"]
    build = runtime["Build test and package runtime image"]
    assert build["uses"] == "./trusted/platform/.github/actions/workbench"
    assert build["with"]["cache-coverage"] == "release-runtime-build"
    assert build["with"]["outputs"].splitlines() == [
        "guest-runtime/bin/${{ matrix.arch }}/flatten-ctl",
        "guest-runtime/native-deps/bin/${{ matrix.arch }}/envd",
        "${{ needs.preflight.outputs.sandboxer_version && 'sandboxer' || 'guest-runtime' }}/bin/${{ matrix.arch }}/sandbox-init",
        "guest-runtime/release-bundle",
    ]
    for component in ("envd",):
        assert "bash /inputs/release/ci/native-cache/native-cache.sh restore-or-build " + component in build["with"]["run"]
    assert "if [ -f guest-runtime/native-deps/deps/build-systemd.sh ]; then" in build["with"]["run"]
    assert "make -C guest-runtime systemd" in build["with"]["run"]
    assert build["with"]["run"].index("make -C guest-runtime systemd") < build["with"]["run"].index("make -C guest-runtime sandbox-runtime")
    assert 'BUILD_MKFS_EROFS="$(command -v mkfs.erofs)"' in build["with"]["run"]
    assert "restore-or-build erofs" not in build["with"]["run"]
    for goal in ("test", "vet", "sandbox-init flatten-ctl", "sandbox-runtime"):
        assert f"make -C guest-runtime {goal}" in build["with"]["run"]
    assert 'if [ "$TARGET_ARCH" = x86_64 ]; then make -C guest-runtime test; make -C guest-runtime vet; fi' in build["with"]["run"]
    # Build and package retain the same private HOME and dependency caches.
    # Source files alone survive a separate Workbench invocation.
    invocations = [step for step in runtime.values()
                   if step.get("uses") == "./trusted/platform/.github/actions/workbench"]
    assert invocations == [build]
    script = build["with"]["run"]
    assert 'scripts/release.sh package runtime "$VERSION" "$TARGET_ARCH"' in script
    assert 'scripts/release.sh validate runtime "$VERSION" "$TARGET_ARCH"' in script
    assert script.index("make -C guest-runtime sandbox-runtime") < script.index("scripts/release.sh package runtime")
    assert script.index("scripts/release.sh package runtime") < script.index("scripts/release.sh validate runtime")
    abi = runtime["Check the released Runtime ABI"]["run"]
    assert "trusted/guest-runtime/scripts/ci-check-runtime-abi.py" in abi and abi.count("--static ") == 2
    assert "src/$init_owner/bin/$TARGET_ARCH/sandbox-init" in abi and "init_owner=guest-runtime" in abi and "init_owner=sandboxer" in abi
    assert names.index("Build test and package runtime image") < names.index("Check the released Runtime ABI")
    assert names.index("Check the released Runtime ABI") < names.index("Upload validated runtime bundle")
    publish = {s["name"]: s for s in workflows["release-runtime.yml"]["publish"]["steps"]}
    assert '--profile release-control' in publish["Bootstrap standard runner"]["run"]
    readers = publish["Export verified Workbench Runtime readers"]
    assert readers["uses"] == "./trusted/platform/.github/actions/workbench"
    assert readers["with"]["sources"] == "workbench-host-tools"
    assert readers["with"]["arch"] == "x86_64"
    assert readers["with"]["cache"] == "false"
    assert readers["with"]["outputs"].splitlines() == ["bin/fsck.erofs", "bin/dump.erofs"]
    assert 'command -v fsck.erofs' in readers["with"]["run"]
    assert 'command -v dump.erofs' in readers["with"]["run"]
    assert 'src/guest-runtime' not in readers["with"]["run"]
    assert list(publish).index("Check and select exact Runtime readers") < list(publish).index("Assemble the two validated architecture archives")
    objects = publish["Restore selected source objects for material validation"]
    assert objects["env"]["SOURCE_SHA"] == "${{ needs.preflight.outputs.source_sha }}"
    assert list(publish).index("Restore selected source objects for material validation") < list(publish).index("Assemble the two validated architecture archives")
    for legacy in (False, True):
        check_publish_source_objects(objects["run"], platform, legacy)
    kernel = {s["name"]: s for s in workflows["release-vmlinux.yml"]["build"]["steps"]}
    kernel_build = kernel["Build test and package vmlinux release"]
    assert kernel_build["uses"] == "./trusted/platform/.github/actions/workbench"
    assert kernel_build["with"]["cache-coverage"] == "release-vmlinux"
    assert kernel_build["with"]["outputs"] == "guest-runtime/release-bundle"
    assert "bash /inputs/release/ci/native-cache/native-cache.sh restore-or-build vmlinux" in kernel_build["with"]["run"]
    assert 'make -C guest-runtime/native-deps test-scripts' in kernel_build["with"]["run"]
    for command in ('package', 'validate'):
        assert f'scripts/release.sh {command} vmlinux "$VERSION" "$TARGET_ARCH"' in kernel_build["with"]["run"]
    print("guest workflows: public callers, dual target identity, source/material/ABI boundaries PASS")


def check_preview_cleanup(job):
    """Run the exact tool gate without installing packages or contacting GitHub."""
    steps = job['steps']
    assert [step['name'] for step in steps] == [
        'Require trusted cleanup controller', 'Check out trusted cleanup tooling',
        'Check preview cleanup tools', 'Delete preview release, assets, and tag']
    assert steps[1]['with'] == {'persist-credentials': False}
    deletion = steps[-1]
    assert deletion['run'] == 'bash scripts/delete-preview.sh "$UNIT" "$VERSION" "$SOURCE_SHA" "$MODE"'
    assert deletion['env'] == {'GH_TOKEN': '${{ github.token }}', 'UNIT': '${{ inputs.unit }}',
                               'VERSION': '${{ inputs.version }}', 'SOURCE_SHA': '${{ inputs.source_sha }}',
                               'MODE': '${{ inputs.mode }}'}
    with tempfile.TemporaryDirectory(prefix='preview-cleanup-tools-') as directory:
        root = Path(directory)
        tools = root / 'bin'; tools.mkdir()
        log = root / 'gh.log'
        gh = tools / 'gh'
        gh.write_text('''#!/bin/sh
printf '%s\\n' "$*" >> "$GH_FIXTURE_LOG"
case "$*" in
  --version) [ "$GH_FIXTURE_MODE" != version-failure ] || exit 37; echo 'gh fixture';;
  'api --help')
    [ "$GH_FIXTURE_MODE" != help-failure ] || exit 38
    [ "$GH_FIXTURE_MODE" = missing-slurp ] || printf '%s\\n' '--slurp';;
  "api repos/$GITHUB_REPOSITORY/git/ref/tags/$VERSION")
    if [ "$GH_FIXTURE_MODE" = auth-failure ]; then echo 'Forbidden (HTTP 403)' >&2
    else echo 'Not Found (HTTP 404)' >&2; fi
    exit 1;;
  "api --paginate --slurp repos/$GITHUB_REPOSITORY/releases?per_page=100")
    printf '%s\\n' '[]';;
  *) echo 'unexpected GitHub operation' >&2; exit 99;;
esac
''')
        gh.chmod(0o755)
        python = tools / 'python3'
        env = dict(os.environ, PATH=str(tools) + os.pathsep + os.environ.get('PATH', ''),
                   GH_FIXTURE_LOG=str(log), GH_FIXTURE_MODE='normal')
        # Deletion has no jq or Go consumer; Python's standard-library JSON
        # parser and gh api --paginate --slurp supply its actual requirements.
        for mode, expected in (('normal', 0), ('version-failure', 37), ('help-failure', 38),
                               ('missing-slurp', 1), ('missing-python', 73), ('old-python', 1)):
            program = 'exec ' + shlex.quote(sys.executable) + ' "$@"\n'
            if mode == 'missing-python':
                program = 'exit 73\n'
            elif mode == 'old-python':
                source = 'import sys; text=sys.stdin.read(); sys.version_info=(3,8); exec(compile(text,"python-version-fixture","exec"))'
                program = 'exec ' + shlex.quote(sys.executable) + ' -c ' + shlex.quote(source) + '\n'
            python.write_text('#!/bin/sh\n' + program); python.chmod(0o755)
            log.unlink(missing_ok=True)
            result = subprocess.run(['bash', '-euo', 'pipefail', '-c', steps[2]['run']],
                                    env=dict(env, GH_FIXTURE_MODE=mode), capture_output=True, text=True, timeout=10)
            assert result.returncode == expected, (mode, result.returncode, result.stderr)
            calls = log.read_text().splitlines() if log.exists() else []
            assert all(call in ('--version', 'api --help') for call in calls)
            if mode in ('missing-python', 'old-python'):
                assert not calls, 'GitHub command ran after an unusable Python environment'
        for ref, accepted in (('refs/heads/main', True), ('refs/heads/release/v1.2.x', False),
                               ('refs/tags/v1.2.3', False)):
            result = subprocess.run(['bash', '-euo', 'pipefail', '-c', steps[0]['run']],
                                    env=dict(env, GITHUB_REF=ref), capture_output=True, text=True, timeout=10)
            assert (result.returncode == 0) == accepted, (ref, result.stderr)
        python.write_text('#!/bin/sh\nexec ' + shlex.quote(sys.executable) + ' "$@"\n')
        for mode, source, accepted in (('normal', '1' * 40, True),
                                       ('normal', 'invalid', False),
                                       ('auth-failure', '1' * 40, False)):
            log.unlink(missing_ok=True)
            actual = dict(env, GH_FIXTURE_MODE=mode, GH_TOKEN='fixture-no-access',
                          GITHUB_REPOSITORY='kuasar-sandbox/guest-runtime', UNIT='runtime',
                          VERSION='runtime-v1.2.3-preview.20261127', SOURCE_SHA=source, MODE='incomplete')
            result = subprocess.run(['bash', '-euo', 'pipefail', '-c', deletion['run']],
                                    cwd=ROOT, env=actual, capture_output=True, text=True, timeout=10)
            assert (result.returncode == 0) == accepted, (mode, source, result.stderr)
            calls = log.read_text().splitlines() if log.exists() else []
            assert all('--method' not in call and 'DELETE' not in call for call in calls)
            if accepted:
                assert 'already absent' in result.stdout
                assert calls == [
                    'api repos/kuasar-sandbox/guest-runtime/git/ref/tags/runtime-v1.2.3-preview.20261127',
                    'api --paginate --slurp repos/kuasar-sandbox/guest-runtime/releases?per_page=100']
            elif source == 'invalid':
                assert not calls, 'GitHub was queried for invalid deletion identity'
    print('Preview cleanup: Python/gh tool failures and non-main controllers rejected without package installation')


def check_runtime_cache_scope(script):
    """The workflow must freeze exactly the shared action's receipt and fail closed."""
    program = script.split("python3 -B - <<'PY'\n", 1)[1].split("\nPY\n", 1)[0]
    with tempfile.TemporaryDirectory(prefix="runtime-cache-scope-") as directory:
        root = Path(directory)
        sources = root / "src"
        sources.mkdir()
        runner_temp = root / "runner-temp"
        source_hash = hashlib.sha256(str(sources.resolve()).encode()).hexdigest()
        expected = runner_temp / ("workbench-cache-scope-123-" + source_hash + ".json")

        def invoke(command, **kwargs):
            assert command[1:4] == ['-B', 'trusted/platform/ci/hosted/workbench.py', 'cache-scope']
            assert command[4:] == ['--sources', sources, '--receipt', expected]
            assert kwargs == {"check": True}
            return subprocess.CompletedProcess(command, 0)

        previous = Path.cwd()
        try:
            os.chdir(root)
            with patch.dict(os.environ, {"RUNNER_TEMP": str(runner_temp), "GITHUB_RUN_ID": "123"}):
                with patch.object(subprocess, "run", side_effect=invoke) as run:
                    exec(compile(program, "release-runtime.yml cache scope", "exec"), {})
                    run.assert_called_once()
                with patch.object(subprocess, "run", side_effect=subprocess.CalledProcessError(1, "cache-scope")):
                    try:
                        exec(compile(program, "release-runtime.yml cache scope", "exec"), {})
                    except subprocess.CalledProcessError:
                        pass
                    else:
                        raise AssertionError("cache source admission failure was ignored")
        finally:
            os.chdir(previous)
    print("Runtime cache: exact host receipt and failed admission propagation PASS")



def check_publish_source_objects(script, platform, legacy):
    """Exercise the actual publish step against a shallow local source remote."""
    with tempfile.TemporaryDirectory(prefix="runtime-source-objects-") as directory:
        work = Path(directory)
        origin, publisher = work / "origin", work / "publisher"
        env = dict(os.environ, GIT_CONFIG_GLOBAL=os.devnull, GIT_CONFIG_NOSYSTEM="1")
        for name in ("GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES"):
            env.pop(name, None)

        def git(path, *args):
            return subprocess.run(["git", "-C", str(path), *args], env=env,
                                  text=True, capture_output=True, check=True).stdout.strip()

        origin.mkdir()
        git(origin, "init", "-q")
        git(origin, "config", "user.name", "Runtime fixture")
        git(origin, "config", "user.email", "runtime-fixture@example.invalid")
        git(origin, "config", "commit.gpgsign", "false")
        (origin / "source.txt").write_text("selected source\n")
        git(origin, "add", "source.txt")
        git(origin, "commit", "-qm", "selected source")
        selected = git(origin, "rev-parse", "HEAD")
        git(origin, 'branch', '-M', 'main')
        git(origin, 'tag', 'v1.2.3')
        capsule = work / 'producer-inputs.tar'
        source_env = dict(env, GIT_CONFIG_COUNT='1', GIT_CONFIG_KEY_0='url.' + str(origin) + '.insteadOf',
                          GIT_CONFIG_VALUE_0='https://github.com/kuasar-sandbox/guest-runtime.git')
        dependencies = []
        owners = ('accelerator', 'sandboxer') if legacy else ('accelerator',)
        source_env['GIT_CONFIG_COUNT'] = str(1 + len(owners))
        for index, owner in enumerate(owners, 1):
            source_env['GIT_CONFIG_KEY_' + str(index)] = 'url.' + str(origin) + '.insteadOf'
            source_env['GIT_CONFIG_VALUE_' + str(index)] = 'https://github.com/kuasar-sandbox/' + owner + '.git'
            dependencies.extend(['--dependency', owner, 'v1.2.3', selected])
            script = script.replace('${{ needs.preflight.outputs.' + owner + '_version }}', 'v1.2.3')
            script = script.replace('${{ needs.preflight.outputs.' + owner + '_sha }}', selected)
        subprocess.run([sys.executable, '-B', str(platform / 'release/producer-inputs.py'), 'freeze',
                        'runtime', 'main', selected, str(capsule), *dependencies], env=source_env, check=True)
        (origin / "source.txt").write_text("trusted publisher\n")
        git(origin, "commit", "-qam", "publisher tooling")
        subprocess.run(["git", "clone", "-q", "--depth=1", origin.as_uri(), str(publisher)], env=env, check=True)
        before = git(publisher, "rev-parse", "HEAD")
        (publisher / 'trusted').mkdir()
        (publisher / 'trusted/platform').symlink_to(platform.resolve(), target_is_directory=True)
        (publisher / 'workbench-selection').mkdir()
        shutil.copy2(capsule, publisher / 'workbench-selection/producer-inputs.tar')
        shutil.rmtree(origin)  # Publication must not need the remote again.
        missing = subprocess.run(["git", "-C", str(publisher), "cat-file", "-e", selected + "^{commit}"], env=env, capture_output=True)
        assert missing.returncode != 0, "fixture must start without the selected commit"
        for source, valid in (("invalid", False), (selected, True), (selected, True)):
            shutil.rmtree(publisher / 'publisher-inputs', ignore_errors=True)
            result = subprocess.run(["bash", "-c", script], cwd=publisher,
                                    env=dict(env, SOURCE_SHA=source, SANDBOXER_VERSION="v1.2.3" if legacy else ""), text=True,
                                    capture_output=True, timeout=30)
            assert (result.returncode == 0) == valid, result.stderr
            assert git(publisher, "rev-parse", "HEAD") == before
            assert git(publisher, "status", "--porcelain", "--untracked-files=no") == ""
            assert (publisher / "source.txt").read_text() == "trusted publisher\n"
        git(publisher, "cat-file", "-e", selected + "^{commit}")
    print("Runtime publish: fixed run objects imported without changing trusted checkout PASS")


def check_abi():
    spec = importlib.util.spec_from_file_location("runtime_abi", ROOT / "scripts/ci-check-runtime-abi.py")
    abi = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(abi)
    for output, static, valid in (
        ("There is no dynamic section in this file.", True, True),
        ("INTERP\nNEEDED libc.so.6\nName: GLIBC_2.38", False, True),
        ("INTERP\nName: GLIBC_2.38", True, False),
        ("(NEEDED) libc.so.6\nName: GLIBC_2.2.5", True, False),
        ("Name: GLIBC_2.39", False, False),
        ("Name: GLIBC_2.38\nName: GLIBC_2.40", False, False),
    ):
        with patch.object(abi.subprocess, "run", return_value=subprocess.CompletedProcess([], 0, output)):
            try:
                abi.validate(Path("fixture"), static=static)
                accepted = True
            except ValueError:
                accepted = False
        assert accepted == valid, (output, static)
    with patch.object(abi.subprocess, "run", side_effect=subprocess.CalledProcessError(1, "readelf")):
        try:
            abi.validate(Path("unreadable"))
        except subprocess.CalledProcessError:
            pass
        else:
            raise AssertionError("readelf failure must fail closed")
    print("Runtime ABI: static inputs and glibc 2.38 ceiling regression PASS")


if __name__ == "__main__":
    check_platform_fixture_failures()
    with platform_fixture(sys.argv[1] if len(sys.argv) > 1 else os.environ.get("KUASAR_PLATFORM_ROOT")) as platform:
        check(platform)
    check_abi()
