# Browser end-to-end tests

Run the Workspace gates from an isolated worktree with `/home/joos/Workspaces/scripts/dev/check run e2e --all` or
`/home/joos/Workspaces/scripts/dev/check run ui-coverage --all`. The project profile declares the application port for both stages;
the Workspace runner uses the machine's browser setting and `AIFLOW_E2E_HOST` to select the browser host and set up the reverse tunnel.
On dev-workspaces this puts Playwright on vm-tools. Check the worktree database guard before either gate.
Direct `make e2e` and `make ui-coverage` invoke the harness without that routing layer and can launch Chromium locally.

`make e2e` (`node tests/e2e/main.mjs`) runs real browser scenarios against a **real command center**, **real agents** and a seeded
PostgreSQL database. The speed test (`internal/agent/testdata/fake-speedtest`) and external Telegram Bot API are replaced by local test servers; the center, worker, database and UI are real.

## What it needs

- A worktree `.env` pointing at a disposable database through `SPEEDTEST_DB_*`, with `APP_ENV` set to `local` or `test`.
  The harness refuses any other `APP_ENV`, then drops and recreates the schema of that database.
- `psql`, Go and Node 22 with `npm ci` done.
- A Chromium: set `PLAYWRIGHT_CHROMIUM_EXECUTABLE` to a local binary, or `PW_TEST_CONNECT_WS_ENDPOINT` to a remote browser server.
  The browser never needs to reach anything but the center started on a loopback port.

For a remote browser that must reach the center, the Workspace gate selects `E2E_HTTP_PORT` (1024–65535) and creates an SSH reverse
forward for that port from the browser host to local `127.0.0.1:<port>`. The center then binds that port on local loopback and the
browser uses the harness origin `http://127.0.0.1:<port>`. Without the Workspace gate, the harness selects a random loopback port.
The UI coverage target reuses the forwarded port for its sequential smoke, wizard and browser unit tests; local runs use random fixture ports.

## What a run does

1. builds the center, the agent and the fake speed test into `.tmp/e2e/bin`;
2. resets the database, migrates, seeds the default owner and `tests/e2e/seed.sql` (five nodes, a week of results, IP changes, alert rules and events);
3. starts the center with `-ui-dir ui`, so the UI under test is the one in the working tree;
4. runs the scenarios of `tests/e2e/scenarios/index.mjs` in order (the shared center is the state they build on), then checks every JSON
   response the browser received against `docs/openapi.yaml` and writes browser JavaScript coverage.

## How the tests are organised: steps, suites, scenarios

| Layer | Where | What it is | Example |
|---|---|---|---|
| **Step** | `tests/e2e/steps/core.mjs` | one small user action or check | `press('Save changes')`, `fill('Node name', 'VM3')`, `toast('Saved')`, `tab('Access')`, `db(sql)` |
| **Suite** | `tests/e2e/suites/<area>.mjs` | a reusable group of steps that carries out one piece of a feature | `nodes.detailAndSettings`, `alerts.ruleLifecycle`, `settings.preferences` |
| **Scenario** | `tests/e2e/scenarios/index.mjs` | a numbered test case: an ID, the area, a title, what it proves, and the suite it runs | `SC-NODE-03 node settings validate, save and refuse a duplicate name` |

A scenario is what appears in a report and what a requirement points at; a suite is where the clicking lives; a step is the only
place that knows how a button or field is found. When the UI changes, fix a step; when a flow changes, fix a suite; when a business rule
changes, add or edit a scenario. IDs are `SC-<AREA>-<number>` and never reused. The full list is generated into
[e2e-scenarios.md](e2e-scenarios.md) (`node scripts/e2e-scenarios.mjs --write`; the script also fails on duplicate IDs or a scenario without
`covers`).

Rules for new scenarios: select by role, label or text, never by position or CSS where a role exists; no fixed sleeps (use `settled()`,
a `waitFor`, or `eventually()` for a value stored a moment after a click); check what the center stored with `db()` or `api()`, not only
what the page shows; put the change back (or order the scenario last) when it alters shared state.

### Settings suite

`tests/e2e/suites/settings.mjs` assembles the groups below. The order in `scenarios/index.mjs` still controls execution.
`steps/settings.mjs` shares the signed-in page, assertions, setting locator and local webhook receiver from `main.mjs`.
The receiver must be ready before starting the suite. Paths in the table are relative to `tests/e2e/suites/settings/`.

| File | Scenario IDs | Setup and ownership |
|---|---|---|
| `general.mjs` | SC-SET-01, SC-I18N-01, SC-SET-13 | Owner preferences, explicit General tab selection before changing language (JOOST-102), and tab overflow in both themes (JOOST-212). |
| `location.mjs` | SC-SET-02 | Speed test choices, provider budgets, write-only keys and location layout. Update engine settings here for JOOST-194. |
| `notifications.mjs` | SC-SET-03, SC-SET-04, SC-SET-09, SC-SET-07 | Write-only channel settings, local webhook deliveries, event templates and quiet hours. JOOST-178 owns the per-node toggle in SC-SET-09. |
| `data.mjs` | SC-SET-05, SC-SET-11 | Seeded results for export and usage, budget retry, warning and pause. The demo UTC helper remains callable without a scenario ID. |
| `access.mjs` | SC-SET-06, SC-SET-10 | Enrolment and API tokens, seeded VM5, installation events and a separate request context without session cookies. |
| `history.mjs` | SC-SET-08, SC-SET-12 | Run after budget actions and node creation/removal. JOOST-197 covers activity redaction. Delivery loading checks (JOOST-128) use `steps/delivery-history.mjs` for seed, gates and cleanup. |

The shared screenshot recorder (JOOST-140) remains in `tests/e2e/evidence.mjs`. Keep captures and cleanup alongside
the affected scenarios in General, Location, Notifications, Data and History. To check missing setup without launching
a browser, run `node --test tests/e2e/settings-fixture.test.mjs`.

## Scenarios

Scenarios cover auth, dashboard, nodes, results, statistics, IP, schedules, alerts, settings and quality, including axe WCAG checks in English and Vietnamese (`SC-QA-03`, `SC-I18N-03`) and the language switch (`SC-I18N-01`..`SC-I18N-04`),
keyboard focus, layout, themes and UI improvements: see [e2e-scenarios.md](e2e-scenarios.md).

The SSH install wizard (host-key confirmation, live progress, failure) is covered against the contract fixture by
`npm run test:wizard`; the SSH, sudo, scripts and PostgreSQL side is covered by the installer integration tests
(see [ssh-installer.md](ssh-installer.md)).

Set `E2E_ONLY=SC-NODE-03,stats` (scenario IDs, areas or words of a title, comma separated) to run some scenarios (sign-in always runs first) and `E2E_TRACE=1` to print every write the browser makes. A filtered run records only the recognized pages it visits and marks its evidence `partial`.

For the JOOST-216 seeded order check, run `E2E_SHUFFLE_SEED=1 make ui-coverage` on a guarded worktree. An odd seed swaps the adjacent Results/Statistics and IP groups. An even seed leaves the groups in their usual order. Both modes keep the sign-in and node setup before the groups, keep later changes in order and log the seed and all scenario IDs. Use the default unseeded command for the regular gate.


### Checking the Alerts confirmation scope

`SC-ALR-03` verifies the stored state of existing alerts after acknowledgement, reopening,
cancellation and confirmation. The final check uses the full snapshot from before that
confirmation and the union of the IDs from both successful previews. Every previewed ID must
be present and acknowledged. One that is already absent from that snapshot is a selected
mismatch and is not counted as a removed baseline row. Every other pre-existing
row must keep its baseline acknowledgement state; a change or removal fails the check. The only
open ID left after the confirmation is the late fixture, so an older open row outside both previews
fails whether it stays open or is acknowledged, and counts as one nonselected mismatch. One row inserted
after the snapshot counts as one added row. Fresh activity is acknowledged only when its ID was
previewed. After the cancellation and unfiltered previews, the fixture inserts an unacknowledged
alert with an event time within the preview cutoff. Cancel and Confirm must leave that late alert
open. The fixture removes each row it inserts.

On a scope failure, the browser gate logs selected and nonselected acknowledgement counts,
mismatches, added and removed rows, and database read exceptions at the named checkpoint. It only
reports counts. A read that fails before a snapshot is available reports `readErrors` and omits the
state counts. A guarded worktree can replay the scenario with `E2E_ONLY=SC-ALR-03 make e2e`.

### Replaying a stale primary dashboard snapshot

From a guarded E2E worktree, run `E2E_ONLY=SC-DASH-07 E2E_DASH_STALE_PRIMARY=1 node tests/e2e/main.mjs`.
The scenario saves the primary six-hour response before inserting its fixture and replays it only for the unfiltered
reload. It checks that the replay ran and that the saved range survived before selecting LibreSpeed again. The filtered
response must report two current IP changes and zero previous ones, and the card must show `New this period`.
Omit `E2E_DASH_STALE_PRIMARY` for normal runs.

## Screenshot evidence (JOOST-140)

Every full run records one baseline image for each of the eleven page types: Sign in, Dashboard, Nodes, Node detail, Results, Statistics,
IP & location, ISPs, Schedules, Alerts and Settings. The quality suite visits all eleven. Filtered runs capture each recognized page the
selected scenarios visit; missing page types are listed in the manifest and do not fail a run explicitly marked `partial`. Optional layout
shots enabled by `E2E_SHOTS=1` use the same recorder, masking and limits.

Images and `manifest.jsonl` are written locally under
`.tmp/e2e/evidence/<run UUID>/<worker UUID-pid-thread>/`. Remote Chromium returns screenshot buffers to the local recorder, so the
files remain in the worktree. The manifest records the source commit, run and worker IDs, scenario, normalized route and page type, theme,
viewport, timestamp, relative image path, status, image and manifest byte counts, coverage, missing page types, added capture time and
gate failures. URL query strings and node IDs are never written. Each worker has a unique directory; files use exclusive creation. Runs
and their evidence are kept until manually removed.

The standard `scripts/verify-final.sh` keeps a failed run under the Git common directory's
`ai-gates/speedtest-final.*` path, outside the disposable stage checkout; a passing run removes only its own root.
Before allocating another run, it reserves the recorder's 256 MiB maximum and refuses if four failed roots already exist
or if existing apparent bytes plus that reserve would exceed 512 MiB. It never deletes evidence automatically.
A final run that fails before the recorder writes can leave an empty root, which still counts toward the four-root limit.

1. Identify the exact path from the run's `preflight: final failed; e2e evidence kept at` log line. If an interrupted
   run has no failure line, use its `preflight: e2e evidence root` allocation line. In either case, confirm that the
   run and its processes have ended and its investigation is complete. Use
   `git rev-parse --path-format=absolute --git-common-dir` to verify that the path is a non-symlink
   `speedtest-final.*` directory directly under this checkout's Git common `ai-gates` directory, which must also
   be a non-symlink.
2. Record the exact path and the hashes of the manifest and masked screenshots that exist. For each missing artifact
   type, record that the manifest or masked screenshots are absent. If the directory is empty, record that as well.
3. Remove **only that exact reviewed root**. Keep any run still under investigation. Recheck root count and apparent
   bytes with `du -sb` before retrying. Never clear the whole `ai-gates` directory.

Scenario failures are captured before runner viewport cleanup. Fixtures that change browser state capture a failing state before their
own restore step. The original scenario error stays the scenario failure if capture fails. A failed capture or cleanup has a separate safe
diagnostic in the manifest and fails the evidence gate. Password inputs, textareas, code blocks, one-time tokens and recovery codes,
two-factor keys, canvases and authenticator QR images are masked on every saved screenshot. If the masked capture fails there is no
unmasked retry. Interruption writes a failure entry and leaves the run summary marked failed when the process can complete its teardown.

The limits are 5 seconds per capture, 8 MiB per image, 256 MiB for images plus manifest per run, and 60 seconds of recorder setup and
capture overhead. The complete run fails its evidence gate if any of these bounds is exceeded, a required page is missing, an image or
manifest write fails, the page closes or is unavailable, or the manifest cannot be finalized. Evidence is test output only; runs never
perform cleanup actions. `tests/e2e/evidence.test.mjs` covers the page inventory, partial coverage, secret masking, parallel output,
failure-state capture, interruption, write errors and limits.

The test process, center and agents run natively in this worktree. When using the Workspaces remote browser, tunnel the fixed
local port to vm-tools and provide the remote Playwright server through `PW_TEST_CONNECT_WS_ENDPOINT`; the vm-tools browser
reaches the center through the reverse tunnel at `E2E_BROWSER_ORIGIN`.

## Scenario boundary

`tests/e2e/runner.mjs` runs the scenarios on one shared page. Before every scenario it resets the viewport to the default 1440x900 and removes open dialogs;
after every scenario, passed or failed, it restores the viewport again. A failure is recorded once, with its screenshot taken before the restoration; a
restoration error is a separate `CLEANUP` record and fails the run. When the viewport cannot be reset, the run stops with an `INFRASTRUCTURE` failure and lists
the remaining scenarios as `UNEXECUTED`. `tests/e2e/runner.test.mjs` pins this, including a real-browser case.

## Coverage of the UI code

`make ui-coverage` runs the E2E suite, the demo/API smoke run, the wizard test and the Node unit tests, each recording V8 line coverage of
`ui/assets/js` (the page is reloaded often, so coverage is taken before every navigation and united), and prints one line per file with
`node scripts/ui-coverage.mjs`. The gate is **85% of lines per file**; `--detail <file>` lists the lines nothing ran. Go packages are
measured with `go test -coverprofile` (see docs/development.md).

The final round of `scripts/dev/check` runs the browser suite once, through `make ui-coverage`: the `e2e` stage of `.ai/project.json` is
marked `coveredBy: ui-coverage`, so it is left out of the final round and every path that used to trigger it triggers `ui-coverage` instead.
`make e2e` and `scripts/dev/check run e2e --all` remain for an ad-hoc standalone run of the same suite.

## Independent engines (JOOST-71)

`SC-ENG-01` enables LibreSpeed on an installed node, checks the new 60-minute
schedule default, changes its interval independently, verifies persistence after
reload, then disables it. `SC-ENG-02` selects LibreSpeed and returns to the primary
engine on dashboard, results and statistics; responses are checked against OpenAPI.
The native harness is approved for this ticket: `node tests/e2e/main.mjs`, without
Docker or the shared browser launcher. Run database suites and browser harnesses
serially because both reset the same verified worktree database.
