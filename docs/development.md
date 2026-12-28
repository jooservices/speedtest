# Development

How to set up, configure, run and test Speedtest locally. Read
[architecture.md](architecture.md) for how the parts fit together.

## Prerequisites

- Go 1.27 or later, installed natively on the Dev Workspaces VM.
- Node and Python only for optional tooling and the UI preview; the Go binaries
  need nothing else.
- PostgreSQL for anything that touches the database; use the shared native
  service on the Workspaces Dev VM, or your own instance elsewhere. Configure
  its address through `.env`.

## Setup

From an existing repository checkout:

```bash
cp .env.example .env
```

`make build` and `make test` work with no further setup. The `.env` file is
only needed when you override a default or set the database password.

## Configuration (`.env`)

Every variable is documented with its default in `.env.example`; the value
shown after `=` there is the default used when the variable is unset or empty.
Only `SPEEDTEST_DB_PASSWORD` has no default — set it before connecting to a real
database, and never commit the real value (`.env` is git-ignored).

The binaries read configuration from **environment variables only**; there is
no automatic `.env` file loader. To run with a `.env` file, export it into the
shell first. Values containing shell-special characters must be quoted (for
example, use single quotes around a literal password); source only a trusted
file because the shell executes it:

```bash
set -a; . ./.env; set +a
make run-center
```

Or set the variables individually for a single command:

```bash
SPEEDTEST_NODE_NAME=vm1 SPEEDTEST_NODE_EXPECTED_DOWNLOAD_MBPS=300 make run-agent
```

Service addresses are never hard-coded to Docker or to a specific machine.

## Delivery flow

Every change is a Jira ticket (`JOOST-<n>`, template v3), developed in its own worktree and merged through a pull
request on `github.com/jooservices/speedtest`:

1. `scripts/dev/develop JOOST-<n> --repo JOOservices/projects/speedtest --description <words>` makes the worktree
   under `.worktrees/` and runs the `setup` of `.ai/project.json` (geo test fixtures, `npm ci`).
2. If the work needs a database, run `scripts/db/tree create joost-<n> --services postgres` in the worktree. It writes
   `.env.tree` with a database, a user and a password of your own. Copy those five values into the worktree's `.env` as
   `SPEEDTEST_DB_HOST`, `_PORT`, `_NAME`, `_USER`, `_PASSWORD` (plus `SPEEDTEST_DB_SSLMODE=disable`) and mark the database with
   `COMMENT ON DATABASE <name> IS 'workspaces-project:speedtest'`. Never use a root account and never print the values.
3. Run `scripts/dev/check quick` during editing. Commit the changes, then run `scripts/verify-final.sh`
   from the Speedtest worktree. It uses `$HOME/Workspaces/scripts/dev/check`. Set `WORKSPACES_ROOT` if the
   Workspaces checkout lives elsewhere. After a successful full run use `scripts/dev/handoff run`.
4. Push with `scripts/git push`, open the pull request with `scripts/git pr create`; CI runs, then the reviewer.
5. After the merge, drop the database: `scripts/db/tree drop joost-<n>`.

The delivery command takes one lock across linked Speedtest worktrees. It runs the quick round on the
current commit and runs lint and the API matrix in full if the path filter skipped them. A failed check,
uncommitted changes, a changed revision or a busy verification slot stops the run before expensive tests.
The standard `scripts/dev/check final` still owns the full suite and creates the proof required to push.
Calling it directly bypasses the early stop because the shared runner collects failures across all stages.
For an isolated diagnostic use `scripts/verify-final.sh --preflight-only`. It cannot issue a push proof.

Commits follow `type(scope): Subject (JOOST-<n>)`, are authored as `Viet Vu <jooservices@gmail.com>` and never
mention an AI. The profile `.ai/project.json` declares the checks (stages).

## Database provisioning

The command center stores everything in PostgreSQL, provided by the shared Workspaces service. There are three kinds
of database:

- the live database — never deleted.
- the test database — wiped on every test run.

The source code does not care which one `SPEEDTEST_DB_*` names; it only refuses destructive operations unless
`APP_ENV` is `local` or `test`.

### Anywhere else

Run your own PostgreSQL and point `SPEEDTEST_DB_*` in `.env` at it, and set `APP_ENV=local`.

### Safety

Migrate or test only on a test or worktree database, never on `speedtest`. Check that `SPEEDTEST_DB_*` names a disposable database before any database operation. Unit tests need no database. Database-backed tests carry the `integration` build tag, run
serially (`-p 1`, they share one database) and refuse to run unless `APP_ENV` is `local` or `test` (guard in `internal/center/db`, helpers in `internal/center/db/dbtest`). Migrations in `migrations/` are
applied by the embedded runner (`make migrate`, `make migrate-down`; see `migrations/README.md`).

Point the worktree `.env` at its owned, disposable PostgreSQL database.
Run `make test-integration` and then `make test-perf-latency` for the full tagged
suite. The first target verifies the pinned geolocation fixtures and runs
functional tests. The second runs both timed measurements sequentially.
The local final check and CI run both targets with race detection.

## Running the center and the agent locally

```bash
make migrate      # apply the schema to the database in .env (a test or worktree database)
make run-center   # HTTP server on SPEEDTEST_HTTP_ADDR (default 127.0.0.1:8080); Ctrl+C stops it
```

The center serves the embedded UI at `/` (set `SPEEDTEST_UI_DIR` to serve `ui/`
from disk while editing it), `GET /healthz` (process) and `GET /readyz`
(readiness; reports the database as "not configured" until a pool is wired), and
writes JSON access logs with a request id. API paths return RFC 9457
`application/problem+json` errors. The business endpoints of `docs/openapi.yaml`
are implemented by later tickets.

The agent is configured by `config.yaml` (default `/etc/speedtest-agent/config.yaml`)
plus the `SPEEDTEST_AGENT_CONFIG` and `SPEEDTEST_AGENT_CREDENTIAL` path overrides:

```bash
go run ./cmd/agent enroll --center http://127.0.0.1:8080 --token <token> --name vm1
make run-agent    # agent run: needs an enrolled credential file with mode 0600
go run ./cmd/agent version
go run ./cmd/agent uninstall
```

Agent building blocks: `internal/agent/config`, `internal/agent/enroll`,
`internal/agent/engine` (Ookla runner, see [engine.md](engine.md)); offline test
helpers (fake speedtest binary, recording center double) are described in
[testing-harness.md](testing-harness.md). Geolocation is in
[geolocation.md](geolocation.md).

### UI preview

The approved interface preview needs no backend. Serve it statically:

```bash
python3 -m http.server 8765 --directory ui
# open http://127.0.0.1:8765/
```

Opening `ui/index.html` directly also works.

## Running tests

```bash
make test     # fetches the geolocation test fixtures, then go test ./...
make vet      # go vet ./...
make build    # go build ./...
make lint     # golangci-lint run
make ci       # vet + test + build + lint, the same checks as CI
make test-integration && make test-perf-latency  # full tagged suite on the disposable database

```

The Go tests today exercise only configuration loading and need no database.
Database-backed tests run against the database named by `SPEEDTEST_DB_*` and only when `APP_ENV` is `local` or `test`.

### `make ci` prerequisites

`make ci` includes `golangci-lint` v2.15.0, which must be on `PATH` (the other
targets only need Go). Install it into the local, git-ignored `.tmp/` directory
if it is not already installed:

```bash
mkdir -p .tmp/bin
curl -fL https://github.com/golangci/golangci-lint/releases/download/v2.15.0/golangci-lint-2.15.0-linux-amd64.tar.gz -o .tmp/golangci-lint-2.15.0-linux-amd64.tar.gz
curl -fL https://github.com/golangci/golangci-lint/releases/download/v2.15.0/golangci-lint-2.15.0-checksums.txt -o .tmp/golangci-lint-2.15.0-checksums.txt
(cd .tmp && sha256sum --ignore-missing -c golangci-lint-2.15.0-checksums.txt)
tar -xzf .tmp/golangci-lint-2.15.0-linux-amd64.tar.gz -C .tmp/bin --strip-components=1 golangci-lint-2.15.0-linux-amd64/golangci-lint
PATH="$PWD/.tmp/bin:$PATH" make ci
```

`.tmp/` is git-ignored, so the local binary is never committed. CI
(`.github/workflows/ci.yml`) runs vet, test and `golangci-lint` with the same
pinned version on every push and pull request.

For another OS/architecture, select its archive from the same release and
replace `linux-amd64` in the download and extraction commands. Verify against
the same published checksums file (on macOS, use `shasum -a 256 -c` with the
matching archive line). Windows uses the release ZIP and SHA-256 verification.

The composed agent loads the current directory's `.env` on `agent run` (exported
values take precedence). See [agent lifecycle](agent-lifecycle.md) for durable
spooling, command progress, atomic configuration and signal behavior. The local
`config.yaml` accepts optional `server_id: 0` (automatic selection) and
`parallel_connections` (1–64 when set), alongside engine, interval and binding.
The center's effective configuration supersedes these bootstrap measurement
settings after a valid ETag update.

## Integration, contract and mutation checks (JOOST-45)

```bash
make e2e               # browser E2E against a real center
make test-matrix       # every docs/openapi.yaml operation must have a test (part of make ci)
make mutation-check    # five deliberate breakages the suite must catch
```

`make test-matrix` also runs in `scripts/dev/check quick` when a changed file matches the stage, so a stale matrix or an operation without a test shows up before the final round.

The profile runs the same checks as CI: its `lint` stage runs `make lint` (golangci-lint and the new-code complexity gate against `BASE`, default `origin/develop`), and its `e2e-scenarios` stage runs `node scripts/e2e-scenarios.mjs`, so a complexity finding or a scenario list that is out of date shows up before the pull request.

`scripts/test-matrix.mjs` finds the test files that mention each operation's path and
regenerates [test-matrix.md](test-matrix.md) (`node scripts/test-matrix.mjs --write`); CI fails on
an untested operation or a stale matrix. The E2E run (`tests/e2e/contract.mjs`) validates every
JSON response the browser receives from the real center against the OpenAPI schemas, including the
envelope (`meta`, `errors: null`) and RFC 9457 problems, and fails on any violation. The browser
needs `PLAYWRIGHT_CHROMIUM_EXECUTABLE` or an installed Playwright Chromium (see below).
`scripts/mutation-check.py` lists its breakages at the top of the file; add one when a bug escapes.

## UI client and store checks (JOOST-37)

The browser has no build step or production npm dependency. For the preview use
`http://<your-preview-server>/?demo=1`, including when opening the HTML file
locally. Without that flag, `api.js` talks only to relative `/api/` paths on the
current origin; no service URL or credential is bundled into JavaScript.
Configure the center through its existing `.env` variables. Demo persistence is
isolated under `st.demo.v1`; remote snapshots, session/CSRF tokens and secrets
are never written to local storage.

The store's synchronous read functions are unchanged. In remote mode, await
`ST.load()` before rendering and subscribe to `remote`/`settings` events.
`ST.remote.status` is `idle`, `loading`, `ready` or `error`; the app shell shows
loading and actionable errors with a Retry button on every route. An anonymous
or expired session goes to `#/signin`; the full sign-in workflow is JOOST-40.
`ST.cancelLoad()` aborts pending fetches; a replacement load cannot publish an
older snapshot. Collection requests follow pagination (100 items per page,
maximum 1,000 pages); excessive responses fail explicitly rather than silently
showing partial data. Results are loaded for the configured time range.

`ST.api.request(path, options)` returns `{data, meta, etag, status}`. Options are
`method`, `body`, `signal`, `headers`, `contentType`, `ifMatch`,
`idempotencyKey`, and opt-in `cacheMs` (clamped to five seconds, memory only).
Errors carry `status`, problem `type`, `errors`, `traceId`, and `retryAfter`.
Writes bootstrap CSRF when necessary, send cookies on the same origin, and are
never automatically retried. Preserve `ST.api.key()` across an explicit retry
of the same create operation. An expired session clears cache and CSRF; a 403
invalidates CSRF before another explicit write. Auth responses bypass caching.
The API store's mutation methods return promises; callers must await them and
handle failures. Page-specific command polling, installation, notification,
secret issuance and server analytics are wired in JOOST-38/39/40/41, rather than
simulated by the data adapter.

Run the optional development checks on the host (Node 22 or later):

```bash
npm ci
npm run lint
npm test
npm run test:coverage
# Use an installed Playwright Chromium, or install into this checkout:
PLAYWRIGHT_BROWSERS_PATH="$PWD/.tmp/pw-browsers" npx playwright install chromium
PLAYWRIGHT_BROWSERS_PATH="$PWD/.tmp/pw-browsers" npm run test:ui
npm audit
```

For a preinstalled host Chromium, set `PLAYWRIGHT_CHROMIUM_EXECUTABLE` to its
binary path when running `npm run test:ui`; the default uses Playwright's normal
browser discovery. CI and supported local hosts need no VM or database. On a
Workspaces machine, run the browser on vm-tools using the `e2e-dev-vm` skill's
remote browser setup, then set `UI_TEST_PORT` to the reverse-forwarded local
port and `PW_TEST_CONNECT_WS_ENDPOINT` to the forwarded Playwright websocket.
The smoke runner connects to that browser when the endpoint is set. The HTTP
fixture server binds only to loopback, serves `ui/`, and returns OpenAPI-shaped
responses.
Ajv checks every read operation's response against `docs/openapi.yaml`.
Playwright runs every route three times in demo and contract-shaped fake-API
modes in both themes at 390, 768 and 1440 px, then checks loading, empty,
error/retry and 401 handoff. This exercises the API client and store against an
isolated HTTP fixture, not the currently incomplete center read handlers; the
real-center UI flows are covered by JOOST-48 after JOOST-38/39/40/41.
Screenshots stay in `.tmp/ui-smoke/`; coverage stays in `.tmp/ui-coverage.json`.
Istanbul maps actual V8 counters from the VM-loaded scripts; the coverage command
requires at least 90% lines per changed data-layer file and 100% lines in the new
API/remote-adapter feature regions. Playwright, Ajv/formats, YAML and the V8 to
Istanbul mapper are development-only dependencies for these checks.

Claude's decision in JOOST-37 comment 24579 defers real-backend browser E2E to
JOOST-48. The fake API checks do not claim staging deployment, real-agent
verification or a complete sign-in implementation. No migration is needed for
this UI-only foundation.

## Go coverage

JOOST-55 requires at least 85% statement coverage in every executable Go source
file and a test exercising every function. The percentage is calculated from
statement counts, not by averaging the percentages of functions. Files containing
only package declarations or embedded assets have no executable statements.

Use a verified worktree/test database from `.env`. Run database suites serially
with `-p 1`, and wait for the entire command to exit before starting another
integration, migration, race or browser suite against that database.

```bash
mkdir -p .tmp
python3 scripts/geo-test-fixtures.py
# Explicitly include the fixture executable: Go's ./... excludes testdata.
go test -count=1 -p 1 -tags integration -coverprofile=.tmp/cover.out ./... ./internal/agent/testdata/fake-speedtest
go tool cover -func=.tmp/cover.out > .tmp/functions.txt
# Fail if any function has never run.
awk '$NF == "0.0%" { print; bad=1 } END { exit bad }' .tmp/functions.txt
# Print each file's statement coverage and fail below 85%.
awk 'NR > 1 { split($1, loc, ":"); total[loc[1]] += $2; if ($3 > 0) covered[loc[1]] += $2 }
END { for (file in total) { percent=100*covered[file]/total[file]; printf "%s %.2f%%\n", file, percent; if (percent < 85) bad=1 } exit bad }' .tmp/cover.out
go test -race -count=1 -p 1 -tags integration ./... ./internal/agent/testdata/fake-speedtest
```

CLI entry-point tests execute the instrumented test binary in a child process,
asserting its exit code and output while retaining coverage of `main`. Preserve
the inherited environment when spawning that binary, except in tests that
require strict isolation: those use an explicit environment allowlist and
forward only `GOCOVERDIR` (when nonempty, resolved to an absolute path in the
parent because the child may run in a different working directory) to retain
coverage. Application settings such as `SPEEDTEST_SPOOL_MAX_BYTES` set in the
parent are never forwarded; isolation tests set them only to prove the child
ignores them. Detailed command logic is
tested through the existing `run` functions. Keep genuinely unreachable defensive
returns, and record their reasons and every remaining function below 100% in the
ticket's verification comment.

### Statistics latency regression

`TestStatisticsQueriesMeetLatencyTargetOnOneYearDataset` seeds five nodes with
one year of half-hourly results (87,600 rows), both engines and two ISPs, plus
600 linked alerts, in the guarded test database. It measures summary, trend,
hour-of-day, heatmap, distribution and bounded events. Each store operation runs
five times; the median of those five must remain strictly below 300 ms and the
slowest below 600 ms (see operations.md for why the two budgets differ). All
five durations are logged, and any query error fails immediately. The summary
and events `EXPLAIN (ANALYZE, BUFFERS)` plans are diagnostic alongside the
store-call budget. The 600 alerts are linked to measured Ookla/Carrier A
results, and both groups (primary engine, all ISPs; Ookla, Carrier A) run as
literal `AC1` subtests. Events are measured on an independent single-connection
test session opened with `jit=on`. The store disables JIT with `SET LOCAL` inside its own
transaction (a savepoint when the caller passes a `pgx.Tx`), so the caller's
session and transaction state are unchanged afterwards. The store sends the events
statement with a per-call `pgx.QueryExecModeDescribeExec` argument. Each call
therefore uses PostgreSQL's unnamed statement and is planned with that call's
filter values. Session settings and the connection's statement cache are not
affected. `TestEventsAC2DisableJITAndMatchDirectQueryAtCap` runs the Ookla,
Carrier A filter six more times on its single `jit=on` session. It then asserts
that `pg_prepared_statements` has no entry whose statement is the events SQL.

Run it with `go test -count=1 -tags integration ./internal/center/stats -run
TestStatisticsQueriesMeetLatencyTargetOnOneYearDataset -count=1 -v` using only a
configured disposable database with `APP_ENV=test`. This test-only change does
not introduce a user flow or change the API.

### JOOST-247 controlled Speedtest fixture

Acceptance test for the slow, recovery and failed-test alerts, loopback webhook receipts and shareable evidence.
It uses synthetic Ookla-schema results over HTTP and never runs a real measurement or sends mail.

    node tests/e2e/acceptance/joost-247-fixture.mjs single [output-dir]
    node tests/e2e/acceptance/joost-247-fixture.mjs reciprocal-A <new-output-dir>
    node tests/e2e/acceptance/joost-247-fixture.mjs reciprocal-B <new-output-dir>

- `single`: one link, four results (40, 40, 40, 180 Mbps), expects one slow alert and one recovery.
- `reciprocal-A|B`: two links with five results each. The named link gets 40, 40, 40, 180 and a failed test, the other stays at 180.
  Expects slow, recovery and failed events on the named link only, three sent webhook deliveries and one shareable report per link.
  Before any alert input it clears both notification quiet-hours endpoints through the settings API and reads the empty window back (API and database), so the run does not depend on the 23:00-07:00 Asia/Bangkok hold.
- The fixture requires an explicitly configured `APP_ENV=local` or `APP_ENV=test` and five `SPEEDTEST_DB_*` connection settings
  for a dedicated loopback database. Before reset it verifies the database, login, owner and fixture marker in a read-only connection.
  A disagreement stops execution and reports the setting names without values.
- The output directory must be new or empty. Reciprocal runs write `ledger.json`, `receipts.json` (actual webhook bodies), `counts.json`
  (owner-scoped counts) and `shareable-link-A.csv` / `shareable-link-B.csv` (redacted reports). Every file is checked for tokens and the
  database password before it is written, and the reports are also checked for private fixture markers.

**Dedicated fixture database**

Create a separate disposable database and set its owner to the fixture login. As owner, apply the fixture marker only to that database:

    COMMENT ON DATABASE speedtest_fixture_247 IS 'speedtest-fixture:joost-247:v1';

Use its name in `SPEEDTEST_DB_NAME`. The fixture resets the entire `public` schema, so preserve native integration and other data in different databases.
An inherited `PGHOSTADDR`, `PGSERVICE`, `PGSERVICEFILE` or `E2E_BROWSER_ORIGIN` in process settings or `.env` causes a refusal before connection.

**Completion marker**

A successful run writes `COMPLETE.json` into the output directory as its last step. Consumers must use an output directory only if `COMPLETE.json` is present. A directory without it comes from a failed or interrupted run and must not be used. Rerun into a new, empty directory.
