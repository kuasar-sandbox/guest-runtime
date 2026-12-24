[English](CONTRIBUTING.md) | [简体中文](CONTRIBUTING_zh.md)

# Contributing to guest-runtime

Use this entry for source changes, component validation and release preparation. Public contribution and shared CI policy are maintained by the project; the component-specific steps below show what to run and what the evidence proves.

## When to propose a change first

**Open a proposal issue for discussion first** if you plan to do any of the following.

- Add a feature, even if it is optional or disabled by default.
- Change a public API, CLI, configuration option, default behavior or compatibility guarantee.
- Change the architecture, component responsibilities, cross-component behavior or protocols.
- Change a persisted format, data lifecycle, trust boundary, deployment requirement or upgrade path.

**You can submit a PR directly** for documentation, tests, a focused fix that restores agreed behavior, or a behavior-preserving internal refactor. If a fix also changes a contract listed above, propose that change first.

Search existing issues and reuse a matching proposal. Discuss a single-component change in its owning repository. For cross-component work, open one RFC in the [project repository](https://github.com/kuasar-sandbox/kuasar-sandbox/issues). Submit each implementation PR in the repository that owns the code.

Explain the use case and why existing behavior falls short. Outline the smallest viable change, its scope and alternatives, and the responsibilities of each affected component. Cover compatibility, security, deployment impact and how to verify the result.

**Wait for a maintainer to explicitly accept the design and scope in the issue before starting implementation or opening an implementation PR, including a draft.** Link the proposal and the acceptance decision in every implementation PR. Passing CI does not count as proposal acceptance.

Target `main` for new features. Use supported release branches for maintenance fixes.

## Contribution workflow

Use a public Fork and a topic branch. Contributors can open issues, review changes
and propose PRs without upstream write access. Maintainers review changes, verify
the CI results and squash merge the PR. Do not push directly to upstream `main`.

## Prepare a Fork

Fork the repository to your GitHub account, then configure HTTPS remotes:

```bash
git clone https://github.com/<your-login>/guest-runtime.git
cd guest-runtime
git remote add upstream https://github.com/kuasar-sandbox/guest-runtime.git
git fetch upstream
git switch -c feat/short-description upstream/main
# edit, test, and commit
git push -u origin feat/short-description
```

For a maintenance fix, start from the supported `upstream/release/vMAJOR.MINOR.x`
branch instead and target that branch in the PR. Enable **Allow edits from
maintainers** when appropriate.

To advance your Fork's `main` without overwriting local commits or uncommitted work:

```bash
git fetch upstream
git switch main
git merge --ff-only upstream/main
git push origin main
```

Commit or safely preserve uncommitted work before switching. If `--ff-only`
refuses because histories diverged, inspect the local commits and resolve the
history deliberately; do not reset or force-push the Fork's main branch as a
routine synchronization step. Create each new topic branch from the freshly
fetched upstream target, not from an unrelated feature branch.

## Pull request requirements

A pull request should:

- have a focused scope and a clear description of the problem and solution;
- link the required proposal and acceptance decision, or any relevant issue for other changes;
- include or update tests and documentation when behavior changes;
- contain no credentials, private keys, tokens, customer data, or unrelated generated files;
- describe validation already performed and any operational or compatibility risk.

Use a draft for early feedback once any required proposal has been accepted. Mark the PR ready for review before merging.

## Guest kernel release inputs

Automatic `vmlinux` version selection and kernel release notes consider only
`native-deps/deps/vmlinux/*.config` and `native-deps/deps/linux-patches/`.
Changes to config comments also count as release input changes.

A change to build scripts, Makefiles, upstream source versions or checksums, or
compiler/toolchain inputs that can change the kernel artifact MUST update a
`native-deps/deps/vmlinux/*.config` file in the same PR. A config comment
explaining why the kernel needs a new release is sufficient when no option needs
to change. Those other build inputs do not independently trigger a kernel release.

This release-intent rule does not narrow CI validation or caching. Candidate
kernel builds and cache detection retain their complete build-input rules,
including relevant script-only and Makefile changes.

## E2E execution requirements

Every `test/e2e/cases/<suite>.<case>.sh` starts with one static
`# e2e-requires: [...]` JSON array below its shebang. The owner format is
`test/e2e/lib/requirements.json` with `{"schema":1}`. Declare the minimum kernel
and service capabilities used by the case and its helpers; use `[]` explicitly
when none are needed. Missing, duplicate or unknown capabilities fail validation.
Normal pinned source selection discovers additions, removals and requirement
changes without a platform case allowlist. Runner labels and placement belong
to the trusted platform configuration, not cases. See the
[capability contract](https://github.com/kuasar-sandbox/kuasar-sandbox/blob/main/test/README.md#static-execution-requirements)
for supported names, checks and historical-input compatibility.

## Explicit race cases

Mark a shared-memory concurrency case with a `TestRace...` name and a nearby
comment explaining the state being exercised. CI runs ordinary tests with
`-skip=^TestRace` and the marked cases separately with `-race -run=^TestRace`.
The shared platform selector compiles only packages containing those marks and
fails on skipped or incomplete selected cases; a goroutine used only for a
functional fixture does not by itself require race instrumentation.

In the six-repository workspace, run
`python3 -B ../kuasar-sandbox/ci/integration/race_cases.py` from this repository
to execute the marked cases, or add `--list` to inspect selection without
compiling tests. Trusted CI supplies the frozen selector through
`KUASAR_RACE_CASE_RUNNER` for owner entries that invoke it.

## Documentation

Follow the [project documentation policy](https://github.com/kuasar-sandbox/kuasar-sandbox/blob/main/CONTRIBUTING.md#documentation-contributions). Maintain full English/Chinese pairs at `name.md` and `name_zh.md` with reciprocal selectors. Preserve requirements, identifiers, examples, diagrams, facts and links; record source-backed corrections. Existing complete English-only material may remain English-only. A summary or language-detector pass is not a complete translation.

## Licensing of contributions

By submitting a contribution, you agree that it is licensed under the license
that applies to the files being changed. New project files without a different
explicit license declaration are contributed under the
[Apache License 2.0](LICENSE). The repository's non-Apache boundaries are
documented in [LICENSE_SCOPE.md](LICENSE_SCOPE.md).

Only submit work that you have the right to contribute. Preserve applicable
copyright, attribution, NOTICE, and SPDX declarations when modifying
third-party or differently licensed material.

## Review expectations

Be constructive and specific. Authors should resolve review conversations or explain why a requested change is not applicable. Maintainers may close stale, superseded, unsafe, or out-of-scope pull requests with an explanation.

## CI admission and merge evidence

The [central CI contract](https://github.com/kuasar-sandbox/kuasar-sandbox/blob/main/docs/ci.md) is the authority for trusted admission, workflow/status identifiers, companions, source selection and merge evidence. The default-branch workflow handles admission. Candidate code receives no control-plane or release credentials.

CI starts automatically on ready PRs from any public fork or the upstream repository. You need neither organization membership nor maintainer approval to start CI. Push updates to the same branch to run CI again on the original PR. Drafts wait until you mark them ready for review. Companion PRs may also come from public forks. CI verifies each companion's current base, head and integration commit.

Before requesting a normal reviewed squash merge:

1. Make the PR ready, target `main` or a supported maintenance branch, and resolve blocking review conversations.
2. Validate the current exact target-base/reviewed-head integration and required tests; skipped, cancelled, failed or old runs do not establish success.
3. Validate each declared companion independently and recheck its repository, PR, base, head, target ref and integration against the recorded source set.
4. Refresh evidence after base/head/companion changes. Body edits do not trigger execution; use the supported Draft-to-Ready event when necessary. Rerun an old event only for a diagnosed transient failure with unchanged admitted inputs.
5. Immediately before merge recheck the live source set. After a companion merges, remove obsolete declarations and rerun remaining candidates.

Do not manufacture statuses, add manual dispatches to bypass admission, weaken branch protection or retain source-fetch credentials in candidate execution. Auto-merge, merge commits and rebase merges are not used. The central contract supplies exact current checks and full trust-boundary details.

## Component build and validation

Follow [Build](docs/build.md) for exact source modes and production inputs. Run package tests using the selected workspace, and use the [prepared E2E guide](test/e2e/README.md) for prebuilt-product tests. The [kernel validation section](docs/vmlinux.md#validation) distinguishes static artifact checks from real boot/ABI evidence. Patch-tree maintenance and safe cleanup are in [native-deps](native-deps/README.md). Shared workflow names and runner routing remain in the central CI contract.
