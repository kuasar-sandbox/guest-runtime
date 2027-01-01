[English](README.md) | [简体中文](README_zh.md)

# Sentry host package

This build module pins the Linux/amd64 user-space kernel for the gVisor executor.
The Runtime Bundle and the guest SDK remain independent. KVM installations can
omit this package. Run `sandbox-ctl run --executor gvisor` with the same inputs
you would use for a supported gVisor sandbox.

## Build and check

Start at a clean guest-runtime commit on a Linux/amd64 host with Go 1.27.5,
GCC, binutils, Git, Python 3.11+, Bash, jq and GNU tar. Use a fresh output
directory for each package.

```bash
export GOWORK=off GOTOOLCHAIN=go1.27.5
bash scripts/release.sh package sentry sentry-v0.1.0 x86_64 build/sentry
python3 -B scripts/test-sentry.py build/sentry
```

The package command validates the archive before returning. The second command
also checks how validation handles mismatches. The archive is
`build/sentry/assets/gvisor-sentry-x86_64-v0.1.0.tar.gz`.

The release tag and Go module version can change independently. To upgrade the
module, update the require line in this directory, run `go mod tidy`, review
the entire dependency diff and coordinate the sandbox-ctl pin. The builder
links the identity from the module's `cmd/kuasar-build-id` and compiles both
helpers from that same verified module directory. The manifest at
`share/sentry.json` records the protocol, build identity, module path, version,
Go checksum, linked dependencies, helper sources and file SHA-256 digests.
Keep the notices in `share/licenses/sentry/` with the archive.

## Publish, install and roll back

Dispatch **Sentry Release** on main with its full commit SHA and an unused
`sentry-vX.Y.Z`. Leave **publish** off for a rehearsal. Rehearsals accept pinned candidate modules. Public releases
require a stable gVisor module version. Publishing creates a
single x86_64 asset and leaves the Runtime Go module tag and Latest unchanged.
This release has no Daily Preview trigger.

Verify the selected release asset size and SHA-256 independently before
extracting it into a fresh staging root with the matching sandbox-ctl.
Verify the three SHA-256 values in the manifest relative to `bin/`.
The launcher expects the following files alongside `bin/sandbox-ctl`.

- `bin/gvisor-bin/gvisor_sentry`
- `bin/gvisor-bin/gvisor-sentry-prewarmer`
- `bin/gvisor-bin/gvisor-proc-umounter`

Ensure the execution account can traverse the entire installation path.
Run `bin/sandbox-ctl gvisor --check` from the staging root before activation.
The module version and checksum, toolchain and build identity must match.
If validation fails, leave the current installation active. Keep the old
installation while memory snapshots depend on its build. Restore those
snapshots using the original CLI and Sentry pair.
