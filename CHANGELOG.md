# Changelog

All notable changes to Speedtest are recorded here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project uses
[Semantic Versioning](https://semver.org/). Changes are added under
`Unreleased` as they merge and moved under a version heading at release time
(see [docs/release.md](docs/release.md)).

## [Unreleased]

### Added
- JOOST-241: add a mail preflight command that checks SMTP reachability, TLS, authentication and envelope acceptance.
- JOOST-219: track scheduled measurements, export slot evidence as CSV and send one overdue alert plus one recovery per incident when enabled.
- JOOST-249: Interval and enable changes now open a review before saving. The review shows daily tests, the measured 30-day traffic estimate and difference, and the shared budget check. Unknown evidence is labelled; see [docs/operations.md](docs/operations.md).
- JOOST-244: correlate failed HTTP requests with Sentry by release, stage and safe request ID while keeping metric labels bounded.
- JOOST-233: check combined release notes against the reviewed changes and ticket list before publishing.
- JOOST-222: add notification metrics for overdue deliveries, oldest submitted age and durable failed and uncertain transition counters, backed by migration 00043, with matching offline alert rules.
- JOOST-252: monthly reports attribute each sample to the ISP plan and node targets in effect at the time it was taken, with per-period plan quality and coverage and new `evidence.csv` and `periods.csv` exports. History starts at upgrade; earlier samples show as unknown.
- JOOST-243: log one safe measurement diagnostic per durably spooled Ookla result that joins the center result by ID and reports stage, exit family, CLI version and pinned fallback retries.
- JOOST-207: run the full tagged integration suite in its own pull-request and develop/master push job using the same `make test-integration` target as the local project profile, with a verified PostgreSQL ownership marker.

### Changed
- JOOST-300: run each Settings keyboard focus behavior per language as its own browser test and report its phase timing when it fails or is cancelled.
- JOOST-263: production deploy and rollback activate a matched pair of immutable Center image and verified agent bundle, and an interrupted transfer does not change the served generation.
- JOOST-227: group Settings browser tests by feature and check the local webhook receiver before running them.
- JOOST-278: show the five Statistics alert timings for each filter group with the revision and run attempt, preserving threshold failures.
- JOOST-211: `make lint-repo`, run by `make lint` and by the CI lint job, lints the default build and the `integration` build with the same configuration, then runs fixture checks proving that tagged tests get `funlen`, that only `gocyclo` is relaxed for integration flows and that docs/quality.md matches the configuration. Two unchecked errors and a formatting defect in integration-tagged tests are fixed; no product change.
- JOOST-289: synchronize the shared location lookup test so a delayed waiter cannot start a second lookup before cancellation.
- JOOST-196: distinguish current speeds from older results on the dashboard. Show paused and offline states and label speed comparisons by verified plan or expected speed.
- JOOST-251: monthly ISP reports label failed-test intervals as measurement gaps and show availability as unknown. Estimated empty schedule slots and recorded heartbeat alerts are counted separately. JSON keeps `downtimeMinutes` and CSV keeps `downtime_minutes` in column 16 as deprecated aliases. Read `measurementGapMinutes` or `measurement_gap_minutes` to distinguish a missing sample from zero.
- JOOST-225: the Alerts Activity tab adds Ongoing and Acknowledgement filters next to importance and ISP and pages through every matching alert, so older ongoing incidents that were already acknowledged can be found again. Acknowledge all now previews the unacknowledged alerts that match the current filters, asks for confirmation and acknowledges only the previewed alerts, in batches when more match, without sending notifications. Viewers can filter and page but cannot acknowledge or reopen alerts.
- JOOST-212: clarify that the language setting changes the whole interface and show a fade where Settings tabs continue.
- JOOST-203: the two suppression comments in the TOTP code are gone. The required HMAC-SHA1 of RFC 6238 is stated once in the linter configuration, scoped to that one file and that one rule with its reason, and the time-step conversion is made non-negative in code instead of excused in a comment. The algorithm is unchanged, so existing authenticator enrollments keep working.
- JOOST-183: the agent identifier parser tests are split into `TestCurrent` and a table-driven `TestParse` with named subtests that cover supported Linux platforms, the legacy default, and malformed or unsupported suffixes (linux/386, windows/amd64, extra slash, trailing text); test-only, no parser change.
- JOOST-176: the statistics latency measurement runs in its own serial stage of the final check instead of inside the concurrent integration stage, with the same build tag, database and budgets, because a measurement in milliseconds cannot share a machine with another stage.
- JOOST-283: integration checks retain failed package and test names in a bounded summary without exposing raw test logs.
- JOOST-172: the final check runs its integration, UI coverage, mutation and Sonar stages as one batch, each heavy stage in its own checkout and its own run-owned test database, so they no longer share one tree and one database.
- JOOST-221: the owner alert rule API accepts an optional `engine` on `POST` and `PUT`. A `PUT` without `engine` keeps the previous pin instead of clearing it. `null` and `""` return 422. Replacing or deleting a rule waits for active evaluations, which share a transaction advisory lock, including when a simultaneous replacement makes the rule newly eligible. See [docs/alerts.md](docs/alerts.md#engine-pins-evaluation-locking-and-rollback).
- JOOST-195: a node card joins on a typed identifier and the dashboard request fails when that identifier is missing, instead of rendering an empty card; notification rendering, the IP API and the dashboard no longer import a neighbouring package for one helper each.

### Fixed
- JOOST-298: keep shared FreeIPAPI requests within 10 per 10 seconds by allowing one in flight across Centers, spaced from completion, with no automatic HTTP replay; pace all Centers to the lowest configured allowance (lowering it pauses FreeIPAPI for one minute), honour `Retry-After` (seconds or HTTP-date) on 429 without a 24-hour cap, reject redirects under the shared ledger and keep a cooldown that cannot be stored from reaching peers or the circuit breaker; the nightly backfill waits for the pacing slot within a limit derived from the provider timeout, counted as `pacing_wait`; needs migration 00050, which merges before the JOOST-272 index migration (to become 00051).
- JOOST-178: synchronize notification toggles in the browser test and verify the per-node state after reload.
- JOOST-271: preserve focus on the same Settings tab or theme option when its page redraws.
- JOOST-273: identify the failing HTTP operation, elapsed time and safe error category in the notification integration test without exposing request data.
- JOOST-210: keep the last validated agent update available when a release refresh fails, and report the time since the first failed check.
- JOOST-194: fleet settings offer only supported engines, GeoLite2 updater saves notify the local updater, unused controls are removed with saved values kept, and the Speed test program now applies only to new nodes once their agent confirms support.
- JOOST-226: lets owners schedule LibreSpeed on a node without Ookla. Upgrade the center first. During an outage a running agent retains its schedule in memory. After restart it waits for the first valid center schedule. Switching engines preserves results and per-engine server pins.
- JOOST-270: expose the selected option of tabs and segmented controls to assistive technology on initial render and redraw.
- JOOST-286: Statistics event reads no longer spend time on JIT compilation. The events query turns JIT off only for its own transaction (a savepoint inside a caller transaction).
- JOOST-220: use the selected time window for bandwidth totals on Dashboard and Statistics, preserve the separate UTC calendar figures, and ignore superseded usage replies.
- JOOST-260: the sidebar keeps the full active node count inside its background when the translation wraps onto two lines.
- JOOST-221: phone layouts give rule descriptions the full row width above the controls. The Alerts editor explains missed heartbeats and IP changes in English and Vietnamese, accepts new IP-change rules and safely edits both original and current defaults. Rejected switches show the saved state and an explanation.
- JOOST-218: record safe delivery failure stages, retry timing, receipt transitions and abandonment in the center logs without exposing recipients, credentials or provider responses.
- JOOST-259: agent credential tests now verify the intended file permissions even when a restrictive umask makes new files private.
- JOOST-280: require a matching request method and route in the API test matrix so comments and rejected response fixtures cannot hide gaps.
- JOOST-287: CI status lookups now retry transient failures a bounded number of times, and deployment is refused unless the full set of required checks is verified as complete and green.
- JOOST-224: run the paced 1,000-result ingestion check once in the serial performance stage so a timeout in that measurement cannot count as a caught mutation. Keep the 10-second request deadline and the 61-second and 5% CPU limits. IP history now reads the stored result and both adjacent samples in one query, saving two database reads per result with an address.
- JOOST-285: report each error, message and recovered panic on its own Sentry scope, so concurrent requests and jobs no longer send events with another capture's tags or without their own fingerprint.
- JOOST-258: Tab and Shift+Tab stay inside the active dialog. Closing it returns keyboard focus to the control that opened it, including after editing an alert condition.
- JOOST-215: new informational alerts are acknowledged and resolved at their event time. They stay visible in Activity and continue to use their configured notification channels.
- JOOST-269: follow the exact staging smoke command to its successful measurement and report provider rate limits and command failures without waiting for the full deadline.
- JOOST-281: preserve a supplied server ID when replaying a result after a lost acknowledgement. The same submission no longer goes to quarantine when only `server.id` is present. A changed ID still returns 409. Server-mismatch alerts compare the reported server, submitted or catalog-enriched, with Center's configured pin read under the ingestion lock; the reported selection snapshot is kept for result reads only.
- JOOST-223: when `test.manual_finished` is enabled, a provider-limited manual test emits one such event that shows its classified reason, respects the configured channels and quiet hours and does not affect failure or recovery streaks.
- JOOST-205: use one failure vocabulary for agent fallback and stored results. A pinned-server deadline can trigger one automatic retry, and the final attempt determines the stored result class. Licence refusals stay in the existing `other` filter.
- JOOST-279: check all six failure labels on Results after the filtered response and table render complete.
- JOOST-277: Fix a flaky test for no retry after caller expiry, with no user behavior change.
- JOOST-276: the map basemap is now opt-in through `SPEEDTEST_MAP_TILES`, so by default the map shows markers only and makes no outside request.
- JOOST-275: show the source of DB-IP location data and report the active City and ASN databases in Settings.
- JOOST-191: Make the pinned server timeout retry test reliably check the engine calls and both command lines.
- JOOST-267: notification channel edits preserve changes saved while Settings is still refreshing, and a blank credential field keeps the saved credential.
- JOOST-266: keep the Dashboard rate-limit hint in sync with the success percentage when the comparison arrives.
- JOOST-261: the dashboard KPI test reselects LibreSpeed after reload and checks the filtered response before reading the IP change count.
- JOOST-217: the mutation check no longer runs the statistics latency measurement. That measurement's budget is a 300 ms median, so JOOST-176 gave it a serial stage of its own, but the mutation baseline and every mutant run of the statistics package still ran it under the mutation stage's load - on one final it reported a median of 306.14 ms with all five samples between 303 and 308 ms and cost the whole run. The test name is read from the Makefile, so it is still declared in one place, and the script's entry point is guarded so its evidence handling can be tested without running a single Go test.
- JOOST-213: the stale-loop alert is split by how often a loop runs, so the nightly geolocation backfill and the retention loop are judged against 26 hours instead of 15 minutes. One threshold over every loop reported the backfill as stale for about 23 hours of every day, and retention was quiet only because the rule excluded it by name; nothing is excluded now, a timestamp that is still unset after a restart is filtered out so neither rule reports time since the epoch, and a loop added to the product without a rule fails a test.
- JOOST-209: every Makefile check target is run by a CI job or a declared stage, or it is gone. The systemd installer test runs with the other installer checks and fails when the Docker CLI is missing. The per-package timing budget runs in the Go tests workflow. The UI job and the `unit-ui` stage run `make test-ui`, and the observability job runs `make test-observability`. The dashboard load recorded on staging on 2026-11-03 is a measurement. `test-db` and `integration-e2e` are removed. CI runs the full tagged suite in separate integration and latency steps. `scripts/check-target-runners.py` fails when a later check target has no runner.
- JOOST-208: the UI coverage gate judges the UI source tree rather than the coverage data, so a file no test loads is reported at zero per cent; a run whose coverage inputs are missing fails and names them instead of exiting zero; a file with an empty line set is not scored as covered; every exclusion is printed with its reason; and the narrower check that runs on a pull request is named for the scope it judges.
- JOOST-264: an email accepted by the SMTP relay is no longer retried if the relay disconnects or rejects QUIT after accepting the message. Email tests in Settings now say the mail server accepted the message instead of claiming it was delivered.
- JOOST-206: the installer verifies the downloaded systemd unit against SHA256SUMS before installing any artifacts, rejects missing or mismatched entries, and reports checksum verification for the agent, unit, and LibreSpeed payload.
- JOOST-204: retire test-only `setSessionCookie` → `serverAuth.setCookie`, `usageFilters` → `usageFilterConditions`, `metricMatches` → `metricObservation`, `newSecret` → `Service.secret`, `newUUID` → `Service.uuid`, `runWithServerFallback` and `runWithServerFallbackTimeout` → `runWithServerFallbackForEngine`, and `catalogEnabled` → `resolveEventSettings`; unknown event keys stay enabled by the live emitter fallback so catalog membership does not block delivery.
- JOOST-265: the shutdown test waits for the measurement engine to start before sending SIGTERM or SIGINT. Both cases check that the interrupted result survives even with a one-byte spool limit in the parent environment.
- JOOST-202: each engine server-list failure test states the timeout next to the class it asserts. A case that checks how a diagnostic is classified waits long enough for a loaded machine to start the child process; a case that checks a timeout keeps a short budget, so it still fails when the engine stops enforcing that timeout.
- JOOST-201: a login lockout stays in force when the limiter is full, and a refused attempt no longer takes a key.
- JOOST-190: OpenObserve provisioning can be checked after it runs. `provision_openobserve.py --verify` compares the installation with the rules the script defines and exits non-zero when a rule is missing, disabled, pointed at a destination that does not exist, or still on the placeholder `speedtest-unrouted`. Repeating `--apply` with the same configuration makes no changes and keeps existing IDs, and a changed rule is updated in place.
- JOOST-189: the release catalogue requires only the agent binaries and unit it serves, so a manifest that also records the unshipped center and migrator binaries loads, and a manifest with no served artifact is rejected.
- JOOST-176: a mutation baseline failure writes its log beside the repository rather than inside the stage's temporary checkout, so the evidence the message points at still exists after the stage is cleaned up.
- JOOST-198: a public address the center has not seen is resolved before the ingest transaction opens, so a slow or failed geolocation provider no longer holds the node row lock; the address is still recorded and resolved on a later attempt.

### Security
- JOOST-193: seed staging with its configured owner password before listening and bind to loopback by default.
- JOOST-192: password changes, `reset-owner-password` and `disable-2fa` revoke active account API access tokens, end the account's sessions, and record both counts in one audit entry without storing token values or hashes.
- JOOST-214: reject token creation if a credential reset revoked the session or the requested token expired while waiting for the account lock.

## [1.1.0] - 2026-12-16

### Added
- Scoped API access tokens and an MCP server built from the OpenAPI document, so another program can read the installation through the same contract as the UI (JOOST-87).
- ISP management: ISP entities derived from ASN and organisation, results and public IP addresses linked to them, per-ISP statistics, comparison, history and plans, and an ISPs page (JOOST-74).
- A choice of speed-test engine per node, Ookla and LibreSpeed, with the engine recorded on every result (JOOST-71).
- An interface language setting in the settings API, validated against the languages the UI carries (JOOST-98).
- `speedtest-agent version --json` prints the agent name, version, platform and identifier as JSON, so a script can read them without parsing text (JOOST-184).
- JOOST-140: indexed, locally stored E2E screenshots for all eleven page types and scenario failures, with secret masking, partial-run coverage metadata, per-run limits and an evidence gate.
- JOOST-102: end-to-end scenarios SC-I18N-02 (Vietnamese survives a reload and no English is left on any page or settings tab), SC-I18N-03 (no axe WCAG 2.2 AA violation on any page in English or Vietnamese) and SC-I18N-04 (owner data stays verbatim in Vietnamese), the Vietnamese titles of the notification events, and a node card whose status chip wraps instead of covering the next card in Vietnamese.
- JOOST-101: a unit test (`tests/ui/i18n.test.mjs`, scanner in `tests/lib/dictionary-coverage.mjs`) fails and names the key when a string passed to a translation helper under `ui/assets/js` has no Vietnamese entry; the guard proves itself against fixture strings.
- JOOST-120: the owner manages viewers from Settings > Access, and a viewer sees the dashboard read-only with the signed-in role shown and no control that changes data.
- JOOST-119: a viewer session is read-only: every write route and every read that reveals accounts, tokens, installs or the audit log returns 403, the one write left open is the account's own sign-in and password, and each refused write is recorded in the audit log as `role.rejected` with the viewer as actor.
- JOOST-100: the whole browser UI is available in Vietnamese through the translation layer (1,195 dictionary entries in `ui/assets/js/i18n-vi.js`), with named placeholders and the owner's own data unchanged; English output is unchanged.
- JOOST-118: every user has a role (owner or viewer; existing users are owners), `auth/me` and login return it, and the owner creates, lists and removes viewer accounts through `/api/viewers`; removing a viewer ends its sessions, and both changes are recorded in the audit log.
- Durable daily and weekly digest scheduling (JOOST-125): owner-local 08:00 period selection, a unique period claim with a time-zone snapshot, lease renewal, retry after a failed enqueue and one completion per period across restarts and concurrent centers.
- Delivery flow (JOOST-94): the project profile `.ai/project.json`, the pull request template and guard, and per-worktree databases from `scripts/db/tree`.
- UI/UX improvements (JOOST-82): failure-class chips in result tables, KPI comparison with the previous period, a one-row mobile top bar, a download icon on exports, a not-enough-data note with expected-speed reference lines on sparse charts, upload percentage of expected in the Nodes table, the engine selector, keyboard fixes and an automated axe accessibility check in the E2E suite.
- Statistics analytics now include p50/p95/p99, an ISP filter, a fixed-window heatmap, week-over-week means and bounded IP/ISP/alert events.
- JOOST-83 (B1): Go function complexity limits, a systemd installer test, UI JavaScript type checking, per-package test timing budgets, and a flaky-test log.
- Monthly ISP and plan report (JOOST-79): per-ISP/per-node metrics, destination-attributed IP changes, an explicit unknown-attribution row, a Unicode PDF and CSV export, a populated UI preview, and optional previous-month e-mail with a renewable lease and stale-claim recovery.
- IP change notifications and alert events now say which address changed to which ("Changed from 203.0.113.1 to 203.0.113.2 (city)"), and every delivered notification carries the event detail line (JOOST-91).
- Configurable application notification events, per-channel templates, preview and reset controls, test-success and recovery deliveries, and security, bandwidth-budget and export event producers.
- Notification delivery history can be filtered by status (`pending`, `sent`, `failed`) and channel (`email`, `telegram`, `slack`, `webhook`), combined with the event filter and paged newest first (JOOST-124).
- Per-engine server catalogs and pins, automatic fallback warnings, and result-time pin snapshots with mismatch reporting.
- Bandwidth accounting by result, node, engine, recorded ISP and UTC period, with monthly projections, optional shared budgets, threshold events and interval cost advice.
- Optional two-factor sign-in with an authenticator app (TOTP) and ten one-time recovery codes, in Settings > Access; the operator command `disable-2fa` is the recovery path.
- Geolocation: ipwho.is, ipapi.co and ipgeolocation.io providers (off by default), consensus mode, and a built-in monthly DB-IP Lite database updater.
- Fixed failure classes on test results; Ookla rate limits use capped exponential backoff, and rate-limited tests are counted separately from success rates and ignored by failure alerts.

### Fixed
- JOOST-200: the statistics latency gate holds the median of its five samples to 300 ms and the slowest sample to 600 ms, instead of holding both to 300 ms. The second measurement is the maximum of the five, not a percentile, and holding it to the median's budget under the name p95 made one slow run fail the whole stage. The rule is now a tested function and the failure names which measurement missed.
- JOOST-128: the Delivery history in Settings ignores a slower, older response once a newer filter or page was chosen, keeps the chosen filters and page when the page redraws, and reloads after a test message finishes so its outcome shows under the current filters; filters and pagination stay usable while a page loads.
- Alert-rule notifications (JOOST-187): unconfigured selected channels are removed before outbox enqueue; when none remain, no delivery row is created.
- JOOST-188: monthly report lease, geolocation backfill and E2E bandwidth fixtures share deterministic clock references across calendar boundaries.
- Viewer accounts (JOOST-120): `createdAt` is UTC and ends with `Z`, matching the API timestamp format.
- OpenAPI (JOOST-94): `/api/stats/events` answers with the statistics-events schema and `getUsageResponse` carries the usage schema again, so the UI contract test passes.
- Statistics events (JOOST-94): the events query computes the ISP and IP changes in one ordered pass, about 40% faster on a one-year dataset, with identical results; the bandwidth usage latency check no longer assumes five node-engine pairs.
- Bandwidth usage (JOOST-94): the usage query aggregates results before joining nodes and ISPs, about 35% faster on a one-year dataset, with identical results; the UI fixture server answers the monthly report and the dashboard scenario waits for the cached snapshot to refresh.
- E2E stability (JOOST-94): the webhook receiver of the E2E harness runs in its own thread so a blocked scenario cannot make a delivery attempt fail, and two sparse-trend fixtures no longer depend on the time of day.
- Installation event streams revalidate the bearer token that opened them, so expiry and revocation stop the stream at its next 10-second check.
- Statistics trend markers render numeric demo timestamps; IP transitions are scoped to known results for the selected engine.

### Changed
- JOOST-115: the /api/v1 parity test compares one successful response per resource area with its deprecated alias (status, body with timestamps masked, headers except Deprecation and Sunset), and names an area that cannot succeed with the fixtures.
- JOOST-134: the end-to-end runner restores the default 1440x900 viewport after every scenario, takes a failure screenshot before that, reports a failed restoration as its own record, and stops with an infrastructure failure instead of starting a scenario under a viewport it could not reset.
- JOOST-112: the project profile runs the same checks as CI: the lint stage runs `make lint` (golangci-lint and the new-code complexity gate) and a new `e2e-scenarios` stage runs `node scripts/e2e-scenarios.mjs`; a test pins both.
- JOOST-142: the quick round of the project profile runs the test-matrix gate, so a stale `docs/test-matrix.md` or an operation without a test is found before the final round.
- JOOST-174: the final check runs the browser suite once, through UI coverage, with the existing 85 percent gate; the `e2e` stage stays callable on its own, and a test pins the gate's exit status.
- JOOST-175: the project test-name patterns also read an acceptance ID from a literal `t.Run` name in Go tests, so the acceptance mapping credits subtests; dynamic names stay out of scope.
- New nodes, missing agent intervals, and newly enabled engine schedules default to 60 minutes; existing schedules retain their configured values.
- JOOST-89: Docker staging nodes (entrypoint, node entrypoint and nodes.sh) default to a 60-minute interval, the staging default offsets spread across it, and the staging interval is written to both schedule tables.
- Results and Alerts ISP filters stay page-scoped; rolling ISP trends use in-range hourly samples, and plan edits preserve explicitly chosen expected speeds.

### Deprecated
- JOOST-109: the spec marks every `/api` operation `deprecated: true` and names its `/api/v1` form in `x-canonical-path`; `docs/api-standard.md` states the REST API rules.
- JOOST-108: the released `/api` paths are deprecated aliases of `/api/v1`. Their responses carry `Deprecation` and `Sunset` headers; the Sunset date is still a placeholder.

## [1.0.0] - 2026-11-06

First production release: command center, agents, web UI, alerts and notifications, audit log, Sentry error tracking,
Prometheus metrics, OpenObserve dashboard and alerts, and the production deploy script (`deploy/prod/prod.sh`).

### Added
- Production deployment of the command center as a container (`deploy/prod`).

### Added
- Advertise published agent releases by platform and show updates for older stable agents.
- Release packaging (`make release`) and the one-line agent installer served by the
  command center at `/install.sh`.
