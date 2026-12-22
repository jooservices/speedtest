# Quality tooling

## Go function complexity

Two passes check function size. Both read the repository configuration files.

1. **Repository gate (`.golangci.yml`).** `funlen` and `gocyclo` are enabled for every package. `gocyclo` has `min-complexity: 30`, so no function outside the exclusion may exceed complexity 30. `funlen` has the limits of 286 lines and 193 statements.
2. **New-code gate (`.golangci-new-code.yml`, `make lint-new-code BASE=<ref>`).** Runs `gocyclo` at `min-complexity: 10` with `--new-from-merge-base`. `gocyclo` reports a function at its declaration line, and the merge-base filter keeps only findings on lines changed since `BASE`. So this pass checks a function only when its declaration line is in the diff: a new function, or an existing one whose signature changed. An existing function whose body changed but whose signature did not is not checked here. The repository gate still checks it at 30, so keep changed bodies within 10 in review. Lowering the new-code threshold is a separate change.

### Exclusion

Integration test files are excluded from `gocyclo` only. The rule in `.golangci.yml` matches any file named `integration_test.go` or `*_integration_test.go`, and `funlen` still applies to them. Their long end-to-end flows are the reason for the exclusion. Do not use the exclusion for any other file.

### Baseline

The baseline was measured with Go 1.27.3 and golangci-lint v2.15.0. The gated `gocyclo` maximum was re-measured on 2026-11-17 after the JOOST-105 to JOOST-107 refactors, with the issue caps disabled so no finding was hidden.

| Check | `go test` build | Integration build | Configured limit |
| --- | ---: | ---: | ---: |
| `gocyclo` complexity, all gated files | 29 | 29 | 30 |
| `gocyclo` complexity, integration test files (excluded) | not gated | 119 | not gated |
| `funlen` lines | 177 | 281 | 286 lines |
| `funlen` statements | 79 | 192 | 193 statements |

The gated `gocyclo` maxima are `TestTwoFactorHTTPLifecycle`, `TestFromEngineOK` and `TestBatchOutcomes` (29 each). The excluded integration maxima are `TestOwnerStatisticsHTTPFlowIntegration` (119) and `TestAgentIngestionProtocolIntegration` (83). The integration `funlen` maximum is `TestNotificationCenterEndToEndAC3Integration` (281 lines and 192 statements, reported by `funlen` at limits of 280 lines and 191 statements). Each `funlen` limit is set above its measured maximum.

### Lowering the ratchet

Lower `gocyclo` `min-complexity` in `.golangci.yml` in small steps, and only after refactoring every function above the new value that the exclusion does not cover. For each step:

1. Run `golangci-lint run --config <temporary config with min-complexity set to the new value>` and fix or split each reported function in the same change.
2. Set `min-complexity` in `.golangci.yml` to the new value.
3. Run `golangci-lint run` and `golangci-lint run --build-tags integration`; both must exit zero.
4. Update the baseline table above with the new measured maxima.

### Running the gates

Go compiles a file only when its `//go:build` constraint holds. A file that starts with `//go:build integration` is left out of the default build, so `golangci-lint run` does not load it, while `golangci-lint run --build-tags integration` does. The repository gate runs both passes with the same `.golangci.yml`, and both must report zero findings. The configuration sets no global `build-tags`, so the default pass still leaves integration files out.

`make lint-repo` is the one definition of the repository gate. It runs, in order:

1. `golangci-lint run`
2. `golangci-lint run --build-tags integration`
3. `python3 scripts/test_integration_lint.py`, which writes dependency-free Go modules into a temporary directory with an unchanged copy of `.golangci.yml` and runs the real golangci-lint on them. An over-limit tagged test is not seen by the default pass, fails `funlen` in the tagged pass and passes once split. A function above the `gocyclo` limit passes in a `*_integration_test.go` file and fails `gocyclo` in a regular test file. It also checks that the limits, the exclusion and the commands in this document match `.golangci.yml`, the `Makefile` and the workflow. It needs `go` and `golangci-lint` on `PATH` and no network.

Run `make lint` before pushing. It runs `make lint-repo` and then the new-code gate against `BASE` (default `origin/develop`).

CI (`.github/workflows/lint.yml`) installs golangci-lint v2.15.0 with `golangci/golangci-lint-action` (`install-only: true`) and runs `make lint-repo` on pushes to `develop` and `master` and on every pull request. It runs the new-code gate only for pull requests (`if: github.event_name == 'pull_request'`).

## Serial performance checks

Run both `make test-integration` and `make test-perf-latency` for database
coverage. The first runs functional tests. The second runs two measurements
sequentially with the same integration tag, database configuration and race
detection. Both are mandatory in the local final check and the integration
workflow on pull requests and pushes to develop and master.

- `TestStatisticsQueriesMeetLatencyTargetOnOneYearDataset` requires a median
  under 300 ms and the slowest of five queries under 600 ms for 87,600 results.
- `TestAgentIngestionLoad1000PerMinuteIntegration` requires all 1,000 results
  within 61 seconds and at most 5% center CPU. See [the workload](api.md)
  for the per-request deadline and metrics.

The Makefile lists both test names in `PERF_TEST`. The functional suite and
mutation runs exclude exactly those names. A slow storage commit on a mutant
could otherwise be mistaken for detection of that mutation. The performance
stage runs the unmodified code once and reports each measurement. Keep other
database-heavy checks on the same host outside this window. On a timeout,
retain the first failed batch, elapsed milliseconds, pool waits, PostgreSQL
commit timings and host I/O for the same time window before retrying.

Measured on 2026-12-17: inside the concurrent batch the median was 320.47 ms against its 300 ms
budget, with samples 182, 334, 299, 320 and 352 ms; the same measurement on a quiet machine on
2026-12-15 reported a median of 237 ms. The budget is not the thing that changes.

## CI suite coverage

The integration job in `.github/workflows/integration-suite.yml` uses the
same two targets as the local final check. Run `make test-integration` for the
functional suite and `make test-perf-latency` for the two serial measurements.
Both use race detection and serial package execution.

| Suite or check | Pull request | Push |
| --- | --- | --- |
| Integration suite | Every pull request | Pushes to `develop` and `master` |
| Go build, unit tests and timing | When Go files, modules, migrations, the Makefile, geo fixture script, timing script, timing budget or workflow change | Every push to `develop` and `master` |
| Go lint and static checks | Every pull request | Every push to `develop` and `master` |
| Script tests | When script, deploy, test, API contract or related Go paths change | Every push to `develop` and `master` |
| UI unit and browser tests | When UI, UI tests, E2E fixtures, the Makefile, npm configuration, jsconfig or workflow change | Every push to `develop` and `master` |
| PR guard | Opened, edited, synchronized or reopened pull requests | Not run |
| Develop gate: staging deploy tests, mutation check and UI coverage | Not run | Push to `develop` only (also available by manual dispatch) |
| Staging deployment and smoke test | Not run | After the Go tests workflow succeeds on a `develop` push; it waits for the other CI checks before deployment |

The pull-request path filters are owned by the corresponding workflow files;
the integration suite and Go lint run for every pull request. The mutation
check remains push-only through the Develop gate, while the complete tagged
integration suite now runs before merge as well as on pushes to both configured
branches (`develop` and `master`).

## Installer under systemd

`make test-install-systemd` builds an Ubuntu 24.04 image with systemd as PID 1, serves fake release files inside the container, and runs the normal root install path. It checks that `speedtest-agent.service` is installed, enabled, and active, then runs `internal/center/installer/uninstall_remote.sh` and checks the service and installed files are removed. The Script tests workflow runs it as its own step, so the eight minutes of container work stay off the final check; the local `scripts` stage runs the other installer checks and keeps the exact command its CI step runs. It stays out of `make ci` because it needs Docker. If the Docker CLI is missing, it prints `FAIL: Docker CLI is required for the systemd installer test` and exits non-zero. If the Docker daemon denies the current group, the script retries through `sg docker -c`.

## UI JavaScript types

`jsconfig.json` checks only `ui/assets/js/` using TypeScript's JavaScript checker. `allowJs`, `checkJs`, and `noEmit` keep the UI in plain JavaScript with no build step; use JSDoc annotations or narrow, reasoned `@ts-expect-error` comments for typing issues. Run `npm run typecheck` or `make typecheck`.

## Unit-test timing

The Go tests workflow runs `make test-timing` on the events listed above.
It runs `go test -count=1 -json ./...` without
integration tags. Keep `-count=1` so the budget uses fresh package timings.
`docs/test-budget.json` sets a 60-second default per package and a 20-second
budget for `internal/center/auth`, based on the 8.74-second maximum observed
in the 2026-11-12 baseline run. The script reports packages over budget and
exits nonzero. Measure a fresh run before changing an override.

## Flaky-test record

Known timing-sensitive tests and their mitigations are tracked in [flaky-tests.md](flaky-tests.md). Add an entry when an intermittent failure is understood; do not weaken a test threshold to hide machine-load noise.

## Check targets

A Makefile target whose name begins with `test-`, or which is named `perf`, `lint`, `check` or `integration-e2e`, is a check target. `scripts/check-target-runners.py` reads the Makefile, every `run` step under `.github/workflows/`, and the `cmd` and `changedCmd` of each stage in `.ai/project.json`. It exits non-zero and prints the name of any check target that is not a `make` goal in one of those places. A longer goal does not count for a shorter one, and a word inside another field (the commit-message pattern includes `perf`) is not a goal. Dry-run, question, touch, help and version modes do not count. The check reads explicit commands and cannot verify runtime conditions, inherited Make flags or the contents of alternate makefiles. The Lint workflow runs this check on every pull request and on every push to `develop` and `master`. The `check-targets` stage runs the same command.

`make test-ui` is the UI unit-test job and the `unit-ui` stage. `make lint` is the `lint` stage.

The local Python stage runs `make python-tests`, one aggregate target that discovers
both `tests/lib` and `tests/observability`, including dashboard and alert checks. CI
does not run that target as a whole. In the Script tests workflow, the scripts job
runs only the `tests/lib` suite. The observability job in the same workflow runs the
`tests/observability` suite and then `make test-observability`, which runs the Vector
configuration tests in Docker. Its Vector step runs even when the Python suite fails, so each outcome is
reported. To run the local equivalent of both parts, use
`make python-tests test-observability`.

The integration job covers the former `test-db` subset. To reproduce the retired
`integration-e2e` chain, run `make test-integration`, `make test-perf-latency`,
`make e2e` and `make mutation-check` in order.

## Dashboard load

`tests/perf/dashboard.mjs` is a measurement. No CI job and no project stage runs it. Measurement on staging, 2026-11-03: 1,470 requests, p50 16 ms, p95 262 ms, center CPU 18% of one core, no errors.
